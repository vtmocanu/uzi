---
title: Why a hosted run costs less than a local agent-team run
audience: contributor
---

# Why a hosted run costs less than a local agent-team run

A uzi run working a PRD end to end (plan, implement, review, MR) spends
noticeably fewer tokens than this repo's own dev-team workflow
(`.claude/agent-team.md`) working the same-sized task in a local Claude Code
session. The reflex explanation is "a cheaper model", and it's wrong: both
sides run on the same tier. The saving is structural, and it comes from four
places uzi's runtime differs from a local multi-agent session. This page
names them, then asks the harder question: is the cheaper run as good?

> **This page is about token spend, which is a different number from context
> fill.** Everything below tallies tokens *consumed* — what a run cost. The
> [lead context meter](./run-activity.md#lead-context-meter) in the Activity
> panel shows something else: how full the **lead's** live context window is
> *right now*, the fill that predicts the SDK's autocompaction. It's read
> once per lead turn from `query.getContextUsage()` and is lead-only — the
> SDK exposes a window for the main-loop session, not for subagents, so
> there's no context-fill number to add to a subagent's cost row.

## How a run's cost is counted

A Claude run's lead makes one SDK `query()` call per turn — the planning turn, then
each implement/review iteration, each resumed on the previous turn's session
id. Before Claude Agent SDK 0.3.277, the SDK reported cost **per `query()`
call, not cumulatively over the resumed session**, so every one of those
turns was its own leg reporting only that leg's tokens and cost, and the
run's total was the SUM of every leg. From SDK 0.3.277 a resumed leg's
`result` frame instead reports the **running total of the whole session**,
so the worker now marks such a frame (`usage_basis: session_cumulative`) and
the server folds it by a per-session high-water mark instead of summing it —
otherwise a resumed run's total inflates several-fold. The run's stored
total (`run_usage_totals`, and every rollup that reads it — the board, `uzi
run list`, `/api/usage`, `/api/admin/usage`) folds each leg by whichever
rule its own frame carries, and the run page's per-phase table shows each
leg's figures exactly, not a running total telescoped down to whichever leg
happened to be largest. Historical runs that predate the per-leg fold were
re-folded once, automatically, from their still-persisted message history on
the first boot after that fix landed; a run that ran on the affected SDK
version before the session-cumulative fix shipped is **not** re-derived —
see [ADR-1079](../adr/1079-run-usage-per-leg-fold.md) for the per-leg design
and the measured under-count it replaced, and
[ADR-1562](../adr/1562-run-usage-session-cumulative-basis.md) for the
session-cumulative fold and what it does not backfill.

### Codex planning and implementation costs

With [separate planning settings](./worker-model.md#planning-model-and-effort),
Codex attributes root usage to the planning model until implementation starts,
then to the implementation model. Historical usage replayed at the switch
stays with planning; child agents retain their own model attribution. Cost
is priced per response on that response's model. A custom model without a
price, or incomplete usage evidence, leaves the affected cost `unreported`
while retaining proven tokens.

The switch does not promise crash recovery of spend. A process crash loses
in-memory accounting and unflushed frames. The next claim starts accounting
for its current phase and treats proved history as a baseline; it does not
reconstruct the missing spend. Delivered frames retain the existing
idempotent, additive per-leg fold. This is not an fsync or storage-crash
recovery guarantee. See [ADR-2555](../adr/2555-run-usage-attribution.md).

A Codex cross-check checker that is expired, superseded or cancelled keeps the
usage its `codex_usage_checkpoint` events recorded (a lower bound). That usage
counts in Spend and analytics, but the checker's own run page does not fold
checkpoint events, so it can show no usage panel. See
[Cross-check](./cross-check.md#rolling-out-activity).

## Rejected runs and failure accounting

Usage outcomes count finished run rows, including runs with no usage. They
cover every terminal run kind except chat: issue, task, prompt, job,
self_improve, mr_rework, ci_fix, cross_check and judge. Chat runs are
conversation sessions and are excluded. The `Runs` count stays primary work
only. Membership is by run status alone: each run is one row, with no
deduplication against its parent run, and cross-check metadata (supersession,
`approved_not_stored`, a negative verdict) never moves a run between buckets.
The numerator and denominator are the same population. A failed
run with `fail_origin = base_diverged` has its own count, as does
`plan_rejected`; neither contributes to the `failed` count, `fail_origins`
map or lifetime failure recency. These definitions apply to personal, factory
and per-user usage in both lifetime and last-seven-day windows:

```text
finished == completed + cancelled + plan_rejected + base_diverged + failed
sum(fail_origins) == failed
failure rate == failed / finished
```

The API emits numeric partition counts, including zero. The usage bar's
**rejected** segment is `plan_rejected + base_diverged`; plan rejections keep
their **stopped** run badge, while required-base rejections show **rejected**.
These remain raw `status = failed` rows. `provider_policy_refusal` remains an
execution failure, counted in `failed` and eligible for judging under the
[existing rules](./judge.md#which-runs-are-judged).
See [required-base rollout compatibility](./run-activity.md#when-a-required-base-has-changed)
for older APIs/workers, optional web fields and the no-backfill boundary.

## Metered, subscription, and unreported cost

Not every run's cost is a real dollar figure. Each run's folded `run_usage`
row carries a `cost_status` of `metered`, `subscription`, or `unreported`,
and every reader that shows a per-run cost branches on that status rather
than guessing from `cost_usd` alone: the run page, `/api/usage`, the admin
usage pages, `uzi run get`'s COST row, and the TUI. `uzi run list` shows no
cost at all (its columns are ID, KIND, STATUS, AGE, HARNESS, TITLE); reach
for `uzi run get <id>` or the TUI for a run's cost from the CLI.

`metered` means a **recorded API-equivalent cost**, not proof of a charge.
Claude uses the SDK-computed figure, folded as described above. Codex uses
uzi's pinned Standard price table in either credential mode (ChatGPT
subscription or OpenAI API key), pricing each response separately. A model
without a price row, an expired promotional row, or missing, unreconciled or
malformed response usage makes the affected model `unreported`; tokens
remain. Standard is an estimation policy: the app-server does not report
the service tier. These figures compare work across harnesses, **not a
bill**; subscription users may also consume purchased credits beyond
included usage.

For old and new Codex price rows, `cache_write` selects the **30-minute
Standard estimate**, not measured cache duration or billed money. Missing TTL
alone never makes a complete positive-write breakdown unpriced; the independent
refusals above still apply. The inspected worker constructions leave TTL unset.
The provider's documented 30-minute default requires both request TTL and
breakpoint overrides to be absent; upstream compaction, child, review, recovery,
inheritance and mixed-breakpoint paths remain unverified. Pricing an actual
12-hour write at the selected 30-minute rate underestimates it, an owner-accepted
residual. There is no duration parameter, 12-hour schema selector or runtime TTL
input. See [ADR-1106's M4 evidence](../adr/1106-codex-harness.md#bounded-worker-construction-and-observed-request-regression)
for verified rates, source quotes and the bounded observation.

Claude summary and Now entries without a provider cost are priced from uzi's
standard Anthropic table. For Haiku 4.5's dated and undated model IDs,
`inference_geo: "not_available"` uses standard pricing: these table rows predate
geographic routing ([usage-report semantics](https://platform.claude.com/docs/en/manage-claude/usage-cost-api#data-residency),
[standard pricing for earlier models](https://platform.claude.com/docs/en/about-claude/pricing#data-residency-pricing)).
The marker stays unpriced on geo-capable models because it cannot rule out a
routing premium. Other non-standard geographies remain unpriced. Haiku 5.5
bills each request by prompt length (input, cache reads and cache writes):
the table carries only its rates for prompts up to 100,000 tokens, not the
higher ones above that. A single call over the threshold therefore stays
unpriced. So does a summary or Now entry whose prompt tokens total more than
100,000, since it can sum several calls and uzi cannot tell which of them
crossed the threshold.
Existing unreported summary/Now rows are not backfilled.

The legacy `subscription` status means **no cost estimate was recorded**.
It can come from a historical run or a worker not yet rolled to the new
pricing behavior. Its tokens remain, but its numeric zero is a storage
placeholder, not a dollar estimate. Older runs are not backfilled: stored
per-model totals lack the per-response evidence needed for the >272K tier.

**One-time maintainer backfill (2026-11-12).** On one deployment, the
maintainer chose a one-off SQL backfill of finished runs whose cost was
`subscription` or `unreported` at zero. It priced each run's recorded per-model
tokens from the price tables above and stored the result as `metered`.
Codex rows used the short-prompt Standard rates times a calibration factor:
the ratio of response-priced cost to short-prompt-priced cost measured on that
deployment's fully metered runs of the same harness. Claude side-channel rows
used the cache-write duration recorded in their usage payloads. These figures
are estimates, not response-level pricing. The factor was measured on a single
model and applied to others. Runs whose token accounting was incomplete keep
only their recorded tokens, so their real cost may be higher. A later usage
refold or a replayed legacy frame can revert a backfilled row. This was a
one-off exception: uzi does not backfill automatically, and the policy above
still holds.

**One-time maintainer backfill of runs with no usage (2026-11-29).** On the
same deployment, the maintainer backfilled the 689 finished runs that had no
usage rows at all, so Spend showed them as `missing`. Each run got one
`run_usage` row with `cost_status` `metered`, so every one of these runs now
counts toward metered coverage, including the ones below whose cost is an
estimate or an imputed zero:

- **Observed responses (6 runs).** Cancelled Codex CI-fix runs that had stored
  per-response usage events but no usage rows. Their tokens are the recorded
  responses, priced with the Codex Standard table. The cost is an observed
  subtotal: these runs never reached a terminal result, so whole-run coverage
  is not proven.
- **Estimates (522 runs).** No tokens were recorded, so each run got an
  estimated cost with model `unknown` and zero tokens:
  - judge runs: the median cost of metered judge runs on the same harness
    within 30 days;
  - interrupted runs with tool calls: the median cost per tool call of similar
    metered runs times the run's tool-call count, or the plain median where a
    leave-one-out test favoured it;
  - runs where model work may have begun without a tool call: a one-step or
    similar-run median;
  - 5 cancelled runs whose records do not show where they stopped: an
    imputed zero.
- **Supported zero (161 runs).** Runs that never started, or that stopped with
  a recorded pre-model failure before the SDK agent started, at zero cost.

The rows carry the session ids `backfill-events-2026-11-29` and
`backfill-estimate-2026-11-29`, so they can be found and removed. Estimated
dollars are not measured spend: about $173.29 of the $175.75 added is
estimated. As with the earlier backfill, a later usage refold can revert a
row, and uzi still does not backfill automatically. Because the Codex
estimates use the model `unknown`, the admin health check for Codex price
coverage reported them as recent usage on an unpriced model for seven days
after they were written; that warning came from the synthetic rows, not from
a missing price.

The UI shows metered zero as **$0.00**. A metered sub-label is
"API-equivalent · Claude SDK", "API-equivalent · uzi price table" for Codex,
or "API-equivalent" when the harness is unspecified. Legacy rows show
"No estimate" with "no cost estimate recorded"; unreported rows show
"Unavailable" with "tokens only · cost unavailable". Both use `n/a` in
dense cells and show no per-run dollar figure, even if an unreported run
has a stored partial cost.

Self and Admin usage retain recorded partial dollars from incomplete runs,
and disclose incompleteness, e.g. "+ 2 runs without a cost estimate and
1 unreported run". The tooltip says "Runs without a cost estimate: tokens
only" and "Unreported runs: cost incomplete; recorded partial costs
included". The Overview Usage card labels this figure "Cost (API-equivalent)"; the per-user
table ranks by recorded API-equivalent cost. Cost share is each user's share
of recorded factory cost in the selected period, unavailable when that cost
is zero. Incomplete-cost disclosures also apply to these shares.

The usage card also shows the count of PRs uzi runs opened and cost per PR for
each window. A PR is a distinct repo and PR number over non-chat runs, counted
once and attributed to the earliest run's user and creation time; open, merged
and closed PRs all count. The PR number records the PR associated with a run's
branch, not proof that uzi created it: an already-existing PR on the branch can
be adopted, almost always uzi's own. "Per PR" is the window's displayed cost
divided by its PR count, "—" at zero PRs, and "at least $X per PR" when the cost
carries the incomplete-cost disclosure. The per-user table has a PRs column
following the window.

Distinct legacy and metered fold rows make the run `unreported` while
preserving its priced rows in aggregates and counting it as an unreported
run. A status conflict on the same fold key instead zeros that row; other
priced rows survive. This preserves the existing SQL, schema and wire
contract. Partial subtotal preservation is the **maintainer decision
(2026-10-09)**; it does not make the incomplete run's cost a complete
estimate.

## Estimated tail of an interrupted session

A Claude run's metered cost comes from the SDK's result frames. When a
session is parked, stopped or crashes mid-turn, the model calls made after
the last result frame are covered by no result, so the metered total
silently leaves them out. uzi records those calls and shows them as an
**estimated tail**, apart from the metered total: the run page's "Estimated,
not in the total" block and `uzi run get`'s EST. TAIL row (`uzi run get --json`
carries it as `usage_estimated_tail`). The design is in
`adr/2014-run-usage-estimated-tail.md`.

- **It is an estimate, with provenance.** The dollar figure is priced from
  Anthropic's official standard pricing page as fetched on 2026-11-23 and
  recorded as a version id (`anthropic-standard-2026-11-23`), shown beside the
  figure and rendered as "~$X.XX estimated" ("<$0.01 estimated" under half a
  cent).
- **Unpriced means unknown, never $0.** A model the table does not know, a
  non-standard service tier, speed or inference geo (Haiku 4.5's
  `not_available` counts as standard, see above), cache writes without a
  consistent 5-minute/1-hour split, or a Haiku 5.5 call whose prompt is over
  100,000 tokens leaves the cost unknown: the tokens are
  still shown, and the cost reads "cost unknown". `uzi run get` then shows
  "cost unknown (unpriced)" with no price-table version, since no table was
  applied.
- **Coverage is stated.** A tail is `complete` or `partial`. A partial tail
  lists why, in these words: the last session was cut off before it reported
  its total (`leg_not_closed`); some model calls were never received
  (`ordinal_gap`); output tokens of the last call were still streaming
  (`output_not_final`); it is unclear whether a later total already counted
  some calls (`superseded_uncertain`); some usage records were dropped
  (`records_dropped`); the per-run usage record limit was reached
  (`record_cap_reached`); coverage could not be determined (`unresolved`). A
  partial tail means real usage may be higher.
- **Hidden when empty.** A finished run normally has an all-zero, complete
  tail; nothing is shown for it.
- **Never added to anything.** The tail is not part of the metered total, of
  the user or admin usage aggregates, or of any budget (no usage budget
  exists). It is shown on the run only.
- **Claude runs only.** Codex and chat runs record no tail.

## Updating prices

Codex's canonical table is `agent/src/codex/codex-pricing.json`; the API
embeds its byte-identical mirror at
`api/internal/codexprice/codex-pricing.json`. Anthropic's estimated-tail
rates and provenance constants live in
`api/internal/anthropicprice/anthropicprice.go`.

No human step: an agent and its review buddy each fetch the official
pricing and model pages recorded in each row's `sources` (or Anthropic's
`AnthropicPriceSourceURL`) independently and agree on the affected rates and
model coverage, recording the sources and rates each checked in the change,
before any date or rate moves. Update the Codex table's `version`
when its pricing changes, and each checked row's `verified_at` to the actual
verification date; review any `promo_review_date` against the official
promotion terms. For Anthropic, update `AnthropicPriceTableVersion` when
rates, model rows or pricing rules change and `AnthropicPriceFetchedAt`
when the official pages are checked. Moving data into JSON does not
re-verify it: the recorded dates retain their original provenance.

Codex pricing requires valid UTF-8 bytes and every JSON string to contain
well-formed Unicode, rejecting malformed byte sequences and unpaired
surrogate escapes even in overwritten values before replacement decoding.
Schema validation then checks final decoded values, with ordinary duplicate
fields retaining last-key-wins semantics.

After a Codex edit, run `task codex-pricing:sync` and include both JSON files
in the change. Run `task nudge:pricing` to review freshness, or
`task nudge:pricing -- --today 2026-11-07 --json`
for a deterministic UTC date and plain JSON findings array. The nudge
reports verification/fetch dates more than 30 days old and promotional reviews within 14 days or already passed.
The script exits 0 whether or not there are findings; invalid sources,
schema or arguments make the script exit 2. Task propagates command failure
using its own status (currently 201). It fetches no prices and changes no
rates. Aging alone does not disable pricing; existing promotional expiry behavior remains.

A weekly GitHub workflow (`.github/workflows/pricing-freshness.yml`, Mondays
06:47 UTC, also runnable by hand) runs the nudge and keeps one tracking issue
labelled `pricing-freshness` in step with the findings: it opens the issue,
rewrites it only when the findings change, closes it when they clear and
reopens it when they recur (`scripts/pricing-freshness-issue.sh`). It never
edits an issue it did not create.
Only the hermetic script tests run in the repository gate.

The read-only `pricing.codex` [Health check](admin-health.md#codex-price-coverage)
warns about recent Codex usage on models without a currently valid price in
the API's embedded release table, distinguishing missing prices from expired
promotions. It counts distinct runs whose usage last folded within seven
days (including redelivery, not exact inference time), and caches results,
including query failures reported as `unknown`, for ten minutes per API
replica. It fetches no rates and does not verify price freshness.

A Codex pricing edit reaches running workers through a release and worker
roll: changing `agent/src` triggers the release's worker-tag autobump.
Updating the API alone does not update workers. During delivery, or with a
cluster-specific worker image tag override, the API's embedded coverage
table and a worker's pricing copy can temporarily differ. Anthropic's
estimated-tail table ships with the API release. After editing this page,
run `task docs:sync` and include its embed mirror in the change.

## The model tier is not the difference

`override_subagent_model` (added by migration `00119_schedule_run_override_subagent_model.sql`,
PRD #305) defaults to `false` on both `run_schedules` and `runs`, meaning a
subagent's own pinned model wins unless a schedule opts in to overriding it.
Ten of the twelve builtin role templates under `api/internal/agenttmpl/builtins/`
pin `model: opus`; `documenter` and `researcher` pin `sonnet`. A local agent-team session
run against the same repo, on a subscription defaulted to Opus, is spending
the same tier for the same role. If a hosted run reads cheaper, it is not
because uzi quietly downgraded the model — it's because it asked the model to
do less redundant work.

## Where the savings come from

### 1. Orchestration is Go, not a model

A run's lifecycle (`queued → claimed → running → awaiting_approval → running
→ completed/failed`, see [ARCHITECTURE.md's Run lifecycle](../ARCHITECTURE.md#run-lifecycle))
is enforced by `api` Go code: the sweeper goroutine, the claim query, the
plan-gate state transition, and the message-persistence path all run outside
any model call and spend zero tokens. The lead itself is **one** resumed SDK
session per run (`agent/src/sdk-executor.ts`): a planning turn, then an
implement⇄review loop of resumed turns capped at `RUN_MAX_ITERATIONS`
(default 5), exiting when the lead calls `signal_done`.

A local agent-team run has no equivalent of the sweeper or the claim queue:
the *orchestrator* — a Claude Code session, not Go code — is what tracks
whose turn it is, relays every teammate's report, and decides what to spawn
next (`.claude/agent-team.md`, "Default flow for a typical task"). That
relaying is itself token spend, and it grows every turn: the orchestrator's
context is the running history of the whole task, not a fixed-size claim
record. A parked uzi run (awaiting approval, waiting on a rate limit) costs
nothing while it waits; an idle round-trip in a local session (a question to
the user, a wait for a teammate) still sits inside the one session whose
context keeps growing underneath it.

### 2. Native project context stays disabled

Claude sessions use `settingSources: []`
(`agent/src/claude-harness.ts`), disabling the SDK's project-settings loader.
Codex uses `project_doc_max_bytes = 0`, an explicitly `untrusted` project and
disabled native extensions/hooks (`agent/src/codex/config.ts`). These are
prompt-injection defenses with a cost effect too: repo configuration is not
automatically loaded through either harness's native project loader.

A subagent's role context is the body of its template (for a builtin, the file under `api/internal/agenttmpl/builtins/`, roughly 2–14 KB per role:
`researcher.md` is the smallest at 2.0 KB, `tester.md` the largest at 13.8 KB,
measured 2026-09-28) plus the runtime block uzi appends to every subagent
(scratch directory, safety and findings rules, `agent/src/prompt.ts`).

The cloned repo's root `CLAUDE.md` reaches a **Claude or Codex lead** through
uzi's worker-read channel **only when the owner or admin enables Repo
instructions** for that repo (default off). It is appended last as a
nonce-fenced `UNTRUSTED, ADVISORY` block, after uzi's guardrail text, with no
change to native loader isolation. One snapshot is read and framed per
execution before the same-run dependency installer and agent turns can write;
Codex also captures before repo-tool provisioning. Root phases, retries and
replacement provider epochs reuse that text and nonce. A fresh execution,
including a newly claimed resume, snapshots afresh. Subagent definitions
receive no advisory block, and their static advice is unchanged. The code
checker's independent consent and frozen-commit contract remain separate.
See [Repo instructions](./skills.md#repo-instructions-opt-in-default-off).

A local Claude Code session auto-loads the project's root `CLAUDE.md` at
session start, by design — this repo's own is 49,756 bytes today — plus
whichever `.claude/rules/*.md` file a touched path pulls in (13–39 KB each)
and any skill in play. That happens once for the orchestrator and then again,
cold, for every subagent it spawns: `.claude/agent-team.md`'s own "Context
handoff" section is explicit that "every teammate cold-starts with no memory
of prior conversation," so a reviewer, an auditor, and a tester dispatched
for one milestone each pay that load independently rather than sharing it
with the lead the way a uzi subagent shares the run's context via the SDK's
own agent orchestration.

### 3. Subagents are in-process, not cold sessions

uzi's subagents are native SDK `AgentDefinition`s, mapped from the same
builtin templates and passed to a single `query({ options: { agents } })`
call (`agent/src/agents.ts`). Each one runs isolated and returns one result to
the lead; it doesn't fork a new top-level session, and it doesn't bloat the
lead's own context with its internal working.

A local agent-team wave is the opposite by construction: reviewer and auditor
"IN PARALLEL," each a fresh Claude Code session pinned to a commit SHA and
handed the coder's diff and report (`.claude/agent-team.md`, step 2). Each one
is a cold start that pays the `CLAUDE.md` + rules load described above again,
on top of whatever it needs to actually review.

### 4. Redundant local work with no uzi equivalent

Beyond the three structural points above, the local workflow this repo
documents does several things a hosted run has no reason to do:

- **Per-milestone gate re-runs across separate sessions.** The coder runs
  `task gate:api` / `gate:web` / … before reporting done
  (`.claude/agent-team.md`, step 1); if a validator wave sends a finding back,
  the coder re-runs the gate again after the fix, and each validator that
  re-checks a fix may re-read the diff from scratch.
- **Interactive design rounds.** A local session can go back and forth with a
  human on a design question before code exists. uzi's plan-approval gate is
  bounded — one plan, one approve/reject/revise cycle per gate, with a
  deadline (`agent/src/runner.ts`'s `gateDeadlines`) — not an open-ended
  conversation.
- **Cold re-reads.** A cold subagent that needs to understand a file
  re-reads it from disk; a uzi subagent sharing the lead's already-warmed
  worktree context by dispatch design does less of that.
- **Idle round-trips.** Waiting on a human, on another teammate, or on a
  clarifying question all happen inside the one session whose context keeps
  growing while it waits, as described above.

None of this is a flaw in the local workflow — it's tuned for maximum
independent scrutiny on work that's still risky enough to want it, which is
exactly the trade-off the next section is about.

## Is a cheaper run as good?

Cheaper is not automatically worse, and it is not automatically fine either.
The honest answer splits by what's being asked.

### Where the discipline carries over unchanged

The adversarial rigor this repo leans on is written into the builtin **role**
prompts, not into `CLAUDE.md` — so `settingSources: []` dropping `CLAUDE.md`
for every subagent doesn't drop the discipline with it:

- `tester.md` mandates mutation testing with positive controls: assert a
  mutation applied *textually*, then assert it changed *behavior*, because a
  mutation that applies cleanly and changes nothing proves nothing.
- `reviewer.md` treats a comment, a docstring, and a report sentence as
  assertions and reviews them as such — the vacuous-assertion catch.
- `auditor.md` carries the control/ANSI/bidi injection lens and the
  compound-predicate tenant-boundary check (a boundary check whose failure
  mode is silent once one half of a compound predicate is removed).
- `lead.md` mandates a single read-only validator wave per landed unit, over
  an immutable `<base>..<sha>`, rather than one end-of-run barrier.

A hosted run allocating the standard roster (reviewer, auditor, tester) is
running the same review lenses a local wave would, on the same model tier,
just without the redundant re-loads described above.

### Where it's genuinely weaker

- **Enforcement is prompt-level, not worker-enforced.** Once the lead calls
  `signal_done`, the worker pushes the branch and opens the MR directly
  (`agent/src/runner.ts`) — it does not re-run `task gate:*` itself. The
  lead's system prompt instructs it to run the repo's test suites
  (`agent/src/prompt.ts`), but nothing on the worker's side blocks a push if
  the lead skips that or the tests were flaky. The structural backstops are
  forge CI (which does run the real gate, independently) and human MR review
  — not a second, uzi-side gate run.
- **Fewer, less-independent passes, chosen by the lead.** A local wave's
  reviewer, auditor, and tester are dispatched by a human orchestrator who
  can escalate depth on a risky change. A hosted run's validation depth is
  whatever the lead template declares and whatever roster is allocated to
  the run; there's no human in the loop deciding to add a fourth pass.
- **No interactive design iteration.** One plan, one approval gate, and a
  bounded `ask_user` — not the back-and-forth a human reviewing a subjective
  design (a UX pass, a TUI redesign) would normally want. This is the axis a
  visually/subjectively judged change is most exposed on; it's not a
  correctness gap, it's a taste gap uzi has no mechanism to close.

### Where uzi is stronger

- **The run judge** ([docs/judge.md](./judge.md), `agent/src/judge-runner.ts`) is a
  genuinely independent retrospective pass: one structured-output model call,
  no tools at all (a deny-all tool hook plus `settingSources: []`, since the
  run's own trace is untrusted input), on the run owner's own Anthropic
  token — a check that can't be talked out of its verdict by the same
  conversation it's reviewing, because it never joins that conversation. Off
  by default, gated twice (admin, then per-user).
- **Forge CI is a structural gate an in-session claim can't fake.** A local
  session's coder self-reports a green gate; a hosted run's fix still has to
  pass the same CI pipeline a human would trust, independently of what the
  agent said about it.

### Net

For a default install (standard roster allocated, forge CI on),
correctness and security verification land at rough parity with a local
wave — same role prompts, same model tier, same review lenses, minus the
redundant reloads. The real gap is in the number of *independent,
human-anchored* checkpoints and in subjective design judgment, not in
intelligence or model tier.

## Practical guidance

To bring a cheap hosted run up to the rigor of a heavy local wave on a risky
change:

- Keep the **auditor** allocated and explicitly mandated on any diff that
  touches a trust boundary.
- Raise the declared validation depth in the milestone's own instructions for
  the security-relevant unit, rather than relying on the lead's default
  judgment.
- Enable the [judge](./judge.md) on high-value runs, so there's an
  independent retrospective pass even though nothing gated the push itself.

And conversely, a local run doesn't have to spend like one: the redundant
gate re-runs and idle round-trips described above are the places to trim
first, before reaching for a cheaper model.
