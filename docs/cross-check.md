---
title: Cross-check
order: 86
audience: user
---

# Cross-check

Cross-check asks the other model family for a second opinion on a run.
**Plan cross-check** is a required gate on opted-in auto-approved plans, and a
check before your review on opted-in plans that stop at the human gate (see
[Checked before your review](#checked-before-your-review)): a Claude lead is
checked on Codex and a Codex lead on Claude, never on its own family.
**Code cross-check** is a separate, opt-in advisory stage before publication:
the other family reads the committed code and its findings go into the merge
request, but it never blocks publication (see
[Code cross-check](#code-cross-check)).

## Browse retained cross-checks

1. Open **Runs** and choose **Cross-checks** in **What to list**. **Active**
   stays at `/runs`; **Past checks** stays at `/runs/history`. Parent and
   checker links open their existing run pages.
2. Choose **All stages**, **Plan** or **Code**. On **Past checks**, optionally
   choose **Didn't finish**, **Raised issues**, **Passed** or **Replaced**.
3. Expand **Show attempt details**, or select a round in the attempt ladder.
   Use **Load older attempts** for earlier rounds and **Load more groups**
   for the next parent page.

History is owner-only, including for admins: it groups your retained Plan and
Code attempts by parent work run. Disabling either cross-check setting does
not hide retained history. The scope control appears when the server confirms
that your account has retained evidence, independently of current settings or
the selected page. While availability is loading, empty, unavailable or in
error, the page shows Runs; an error offers **Retry availability**.

Clicking a scope saves a browser preference under your user ID and updates
`scope=runs` or `scope=cross-checks` in the URL. A valid URL scope overrides
the saved preference for that visit without saving it. Preferences and pending
responses are guarded by account identity; blocked browser storage can prevent
saving the choice. See [Runs navigation](./run-activity.md#find-a-run-or-cross-check).

### Active groups and attempt filters

A group is Active if any retained attempt is pending without a recorded
interruption, or has a valid linked checker child whose status is not
completed, failed or cancelled. The child must match the owner, parent,
cross-check kind and checker harness. This union includes earlier attempts,
independently of the parent run's status. A completed parent can therefore
have an Active check group. Past checks have no active retained attempt.

Stage and outcome filters select attempts, not lifecycle. A group with no
matching attempts is absent from that filtered page; hiding an active attempt
does not make the group Past. Hidden-active context explains active evidence
outside the loaded slice or filters.

Read **Check**, **Verdict** and **Effect on run** separately. Execution
describes pending/running, finished, failed-to-finish, could-not-start,
replaced or interrupted evidence; a recorded review can survive missing child
metadata without proving that execution finished. Missing or unrecognized
values remain unknown or not recorded. An absent valid child has no checker
link. A historical approval concerns an earlier plan candidate and does not
certify a later candidate or human revision. A Plan verdict recorded before the
lead lost custody shows as that verdict (passed or raised issues) rather than
as interrupted, keeps its interruption time, and stays historical. Cause, next action and effect
can be unrecorded; the history view grants no new approval or policy effect.

### Page sizes and continuation

The group count is **groups on this page**, not a global total. Each group
shows loaded attempts, attempts excluded by filters, remaining matching
attempts and **Loaded range:**. **Earlier rounds omitted: load older attempts**
means the bounded slice has more matching history. CLI counts likewise
distinguish shown, matching retained, filtered out and total retained attempts.

The default group page has up to 25 parents (maximum 25, minimum 1), ordered
by latest retained attempt creation time, then parent ID, descending. Each
parent initially returns up to 10 attempts (range 2–20). Selection takes the
newest bounded window, Code before descending Plan rounds; display then runs
chronologically through Plan rounds followed by Code. Earlier attempts need
explicit continuation; they are not automatically drained.

Active checks poll every 10 seconds while visible. For groups still on the
same query page, refresh retains loaded older windows, uses fresh evidence
for overlapping rounds and preserves the explicitly advanced older cursor.
Older loaded attempts outside the refreshed window show **Last observed** and
**not refreshed** labels. Their previous active flags do not count as current
activity; the group explains active evidence outside its refreshed attempts.
Reload the page, then load older attempts again to refresh that evidence.
Changing filters or pages resets that loaded query. Separate requests are not
a snapshot: groups can move, attempts can change and continuations can report
`refresh_needed` when lifecycle no longer matches. Refresh without cursors
using the same filters in that case.

The owner-scoped API is `GET /api/cross-checks`, with availability at
`GET /api/cross-checks/availability`. It accepts `lifecycle` (active/past),
`stage` (all/plan/code), `outcome` (any or the Past-only choices above),
`limit`, `attempt_limit`, `cursor` and repeated `attempt_cursor`.
Group cursors are limited to 512 encoded bytes; attempt cursors to 256 encoded
bytes each, at most eight distinct parents per vector and 3072 aggregate
encoded bytes. The full request target is limited to 4096 bytes. Group and
attempt cursors cannot be combined; keep lifecycle, stage and outcome
unchanged when continuing. Cursors are opaque keysets, reauthorized for the
current owner on each request, not authority or a snapshot.

The JSON envelope is `groups` plus optional `next_cursor`, bounded to 2 MiB.
Each group carries parent identity/status, `latest_at`, `active`,
`total_attempts`, `matching_attempts`, `active_attempts`, `active_hidden`,
optional `active_context`, `attempts`, optional `older_cursor` and
`omission`, and `refresh_needed`. Attempts carry stage/round, raw normalized
`result`, `review`, `execution`, cause in `reason`, nullable `findings_count`,
`created_at`, nullable `decided_at`/`interrupted_at`, `deadline_at`,
nullable `child_id`/`child_status`, `child_context`, nullable `model`/`effort`,
`historical`, `active`, `effect` and `next_action`. This bounded summary
does not fetch full findings, candidate text or checker activity.
See [CLI history](./cli.md#cross-check-history) for explicit continuations.

## 1. Enable Plan cross-check

In **Settings → Run defaults → Cross-check**, enable **Plan cross-check**.
It is off by default and requires a usable credential for each family: for
each of Claude and Codex, a selected, usable [model provider](./providers.md)
source counts, a selected but unusable source refuses the setting even when
you also hold that family's vendor credential, and with no source selected the
vendor credential is checked as before. An owner with a usable Claude source, no
Codex source and a usable vendor Codex credential can enable it (#4762); their
Codex-lead checks run on a Claude checker on that source (#4322 M2). The setting applies to new eligible runs, not existing runs. On an auto-approved
run it covers issue, prompt, self-improvement, CI fix and merge request rework
plans that reach the auto-approval gate. On a run that is not auto-approved it
covers issue, prompt and CI fix plans, checked before your review (see
[Checked before your review](#checked-before-your-review)). Gateless tasks and
plans supplied at creation are outside both. Turning it off affects future
runs only.

The **Plan cross-check** row has independent model and effort choices for
Claude and Codex. At **Default**, the model follows that family's worker
default and the effort is the cross-check default, `high`, whatever your worker
effort is. Or choose a hard pin, including a custom model ID or a lower effort. A model
pin does not pin effort, and an effort pin does not pin model. Pins do not
substitute models, clamp effort or retry on a default. The Claude cell
configures the Claude checker that checks a Codex lead; at Default its model
follows your Claude worker default. On a [Claude provider](./providers.md#cross-check-on-a-claude-provider)
that model must be in the provider's map, and a checker with no model at all
resolves `sonnet` through it. Only a vendor Claude checker (no Claude source)
beside a Codex provider lead needs a model: a Cross-check pin, a Claude worker
default or a lead template model. Pin the full model ID there, because the
same-model guard compares an alias as written.

## 2. Wait for the checked plan

Required runs wait for a worker advertising `cross_check_v1`. A **Claude
lead's plan is checked on Codex** and a **Codex lead's plan on Claude**, in a
separate, read-only checker run. The checker is always the opposite family of
the lead; it never falls back to the lead's own family.
On a worker advertising `cross_check_rounds_v1`, changes requested (REVISE)
go back to the lead automatically within the revision budget. Each revised
candidate gets a fresh check and deadline; an APPROVE of the latest exact
candidate permits implementation after the server acknowledges the matching
plan. Checker findings arrive as fenced, potentially wrong or hostile
advice. The revision prompt tells the lead to verify them against the code,
issue and uzi rules, and to decline conflicting advice.

The default budget allows four automatic revisions (five checked candidates),
with a configurable integer range of 0–4. Explicit choices remain authoritative;
existing sequences keep their immutable first-candidate enabled/limit snapshots,
so configuration changes affect new checks only. Older `.env` files explicitly
setting `PLAN_CROSS_CHECK_MAX_REVISIONS=2` keep 2 after upgrading until the
operator removes the line or sets it to 4; only installations without the line
take the new default. Superseded attempts count across generations too,
including recovery after worker loss; they do
not spend your human revision allowance. Exhaustion normally parks with
`plan cross-check: revisions exhausted`. A round-capable worker with a zero
budget exhausts on its first REVISE; an older worker keeps the changes-requested
human gate. See the [issues-mode exception](#issues-mode-proposals-after-exhausted-revise). BLOCK, timeout, failed or unavailable checker, refused candidate/diff
and submit failure retain their human fallback or terminal delivery exception.
A Codex lead consumes automatic REVISE rounds without spending its human
revision allowance, and implements from the approved canonical checked plan,
which remains authoritative. An approval may also carry non-gating advice
(see [Coverage advice](#coverage-advice)). Its worker must advertise
`cross_check_codex_lead_v1` to submit for a check. A Codex lead on a worker
without it, or on an api that does not signal support
(see [rolling out](#rolling-out-codex-lead-checks)), keeps the older park, with
`plan cross-check: not yet supported for a Codex lead`, and waits for a human.

Checker runs use a dedicated cross-check lane (one slot by default); the lead
holds its run slot while waiting. A worker supporting both families can check
its own Claude lead on Codex even with a run cap of 1. A Claude checker (for a Codex lead) additionally requires
`cross_check_codex_lead_v1` on the worker that claims it; without one it stays
queued. One that runs on a [model provider](./providers.md#cross-check-on-a-claude-provider)
also needs `claude_provider_checker_v1`. Code cross-check has its own, stricter placement
(see [Code cross-check](#code-cross-check)).

Plan and Code checker children (`kind = 'cross_check'`) in both harness families
are hold-free and exempt from the owner's recovery custody admission limit.
This is separate from the bounded continuation exemption for code-publishing
runs; judges and jobs gain no exemption. Owner identity, current parent,
generation and round, deadline, protocol, vault, credential, checker-slot and
worker eligibility requirements still apply.

The lead's worker is preferred. Another eligible worker of the same user may
claim the child after `WORKER_AFFINITY_GRACE` (default 2 minutes), except a Codex
child that has already been claimed (generation 1 or later): it stays held for the
worker that last claimed it and fails at its deadline as usual if that worker does
not return ([ADR-4476](../adr/4476-codex-claim-provenance.md)). A cordoned
worker may still claim its own pinned child; maintenance fences and worker
quarantine remain authoritative. An ephemeral worker may check its bound lead
or the child it was provisioned for, but cannot take another lead's child.
An eligible own lane with space avoids provisioning another pod; a full or
unsupported lane follows the existing capability-gap and saturation policy.

During a mixed-image rollout, older workers with a NULL (unadvertised) slot cap and
no `cross_check_lane_v1` capability can still take plan checks on ordinary run
slots. Explicitly disabling the lane with `WORKER_CROSS_CHECK_SLOTS=0` does
not enable that fallback; incomplete lane-aware negotiation cannot fall back
either. See [worker setup](./worker-setup.md#cross-check-slots)
for capacity and isolation limits. Checker children remain hidden from the
ordinary Runs scope; the Cross-checks scope groups retained attempts by parent.
Worker capacity shows runs and cross-checks separately.

A non-null Codex model or effort pin also requires
`cross_check_pins_v1`; a custom resolved Codex model independently requires
`codex_custom_model_v1`. Unpinned round-1 checks remain eligible on older
`cross_check_v1` workers; later rounds additionally require
`cross_check_rounds_v1` on the same worker. These requirements apply to both
dedicated-lane claims and negotiated legacy run-slot fallback. Missing
capabilities leave the child queued.

The verdict deadline includes queue time. Waiting for the check is
excluded from the lead's wall budget. See [Configuration](./configuration.md#cross-check-settings)
for timeout defaults and bounds. A claim-time snapshot freezes the delivered
model, effort and their independent sources for that attempt. A new round
resolves pins at its own claim time; earlier records remain unchanged.
Local syntax, family, effort and
capability checks precede credential delivery; a capability race requeues.
Recognized authenticated rejection of a pinned model at checker startup fails
the child with `plan cross-check: checker unavailable` and forces a human gate.
Other startup failures follow the existing cross-check failure path.

A Claude checker also fails with `plan cross-check: checker unavailable`,
and the lead parks for a human, when your Claude credential is unavailable or
disabled at claim time, or the automatic Claude pool is empty. No credential is
delivered, and your non-pooled default is never spent. A locked credential
vault remains a transient wait for protected users; Off users have no unlock
dependency (see [Vault choice](./anthropic-token.md#vault-choice)). A pinned Claude model the account cannot use
(the SDK reports `model_not_found`) is treated the same way. With a Claude model
provider selected, an unusable source is unavailable the same way, and your
Anthropic token is not used instead (see
[Checks on a Claude model provider](#checks-on-a-claude-model-provider)). A
checker session whose confinement cannot be confirmed at startup fails the check
with `confinement_failed`.

### Issues-mode proposals after exhausted REVISE

An auto-approved scheduled prompt run whose frozen output mode is `issues`
can proceed with the exact last checked candidate after a valid REVISE
exhausts the automatic revision budget, including when that budget is zero.
The run records **Changes requested; proceeded without approval** in its
cross-check summary. The checker verdict stays REVISE. Human-gated runs and
BLOCK, invalid findings, timeouts, unavailable checkers, and refusals keep
their existing fallback.

Continuing requires a server grant and support on the worker
(`issues_mode_proceed_v1`). If either side is too old or the grant is refused,
the run takes the human gate. Once proceeded, the run can only be reclaimed
by a capable worker. The grant fences checkpoint publication, and held
recovery stays private.

A public proposal requires a proven empty diff and readable checker findings
with no error items. It carries a fixed notice about the exhausted check.
If there are error items or the findings cannot be read, the proposal stays
in the private run report. The API does not attach raw findings to the public
issue. An author may still repeat feedback from an earlier revision round
in the proposal text.
A non-empty or unverifiable diff stops the run before publication. See
[proposal output](./scheduling.md#proposal-output-mr-or-issues) and
[rollback](../deploy/README.md#rolling-back-issues-mode-continuation).

### Automatic plan revision contract

The complete automatically revised `plan_md` must include the exact heading
**Cross-check dispositions**, with one disposition for each item delivered by
the immediately preceding check: addressed (where and how in the plan), or
declined (rationale and inspectable evidence). Older entries are optional.
Round 1 does not require dispositions. The checker assesses only dispositions
and inspectable evidence supplied in its input; previous findings are not
supplied separately, so it cannot establish completeness against the preceding
check's items. In round 2 and later, missing or incomplete defect dispositions
identifiable from that input call for ordinary REVISE, never BLOCK solely for
that omission.
Coverage notes use `Requirement gap:` or `Coverage uncertainty:`. Disposition
them where useful; a missing or declined prior coverage disposition alone
never justifies REVISE, BLOCK or another round. Defect disposition rules remain
unchanged; a supported decline cannot waive a mandatory defect requirement.
The checker engages with the rationale and accepts evidence-supported declines
as appropriate. Before repeating a finding that a supplied disposition declines,
the checker names in that item's rationale the evidence or scope ruling the
decline cites and explains why it does not resolve the finding; it accepts the
decline when that inspectable evidence resolves the finding. Unchanged evidence
can still support REVISE for a demonstrated defect under the existing rules,
BLOCK stays BLOCK, and a decline never turns an unresolved defect against a
mandatory requirement into approve. This is a checker instruction only: previous
findings are still not supplied, and tests pin the instruction, not fewer
repeated findings or rounds. An uninspectable instruction claim must be explicitly unverified;
it alone cannot establish an exception to an inspectable requirement. Actual
instruction precedence is unchanged.

The aim is for rounds to converge rather than grow. The lead's automatic plan
revision prompt asks it to close each finding with the smallest change that
resolves it: narrowing the stated claim or scope, or a decline supported by
inspectable evidence, is preferred over adding new mechanism, and any mechanism
the lead does add is new review surface for a later check, so it should stay
minimal. This applies to automatic plan revisions only; the code-stage repair
prompt is unchanged. In any round, when the plan makes an unsupported
guarantee, the checker brief asks the checker to name in that item's rationale
the smallest remedy the evidence supports and to recommend narrowing the claim
when the narrowed claim still satisfies the governing requirements. Its
severity and verdict rules are unchanged, and it is told not to infer in which
round or revision a defect was introduced. Neither narrowing nor a supported decline
waives a mandatory requirement or any safety, security or data-integrity rule.

Lead and checker plan prompts share a bounded, static worker fact: temporary
file-tool and shell artifacts, including test logs and review exports, belong
under `.uzi/scratch/` in the worktree. Environment overrides are evaluated by
actual effects, including inherited children; the plan must name the effects
it relies on. Relocating script logs and inherited Go build/test temporary files
to permitted scratch is not alone a bypass. Neither a variable name nor its
destination proves harmlessness: effects on configuration, credentials and test
behavior need inspectable evidence. Reject overrides that skip, select, narrow
or otherwise weaken required validation, or violate an applicable explicit
restriction.

Plan checkers (not the lead, and not the code checker) also get a severity rule
for placement (#5160). An explicit placement requirement from the issue, a PRD
it links, or the run owner (verified through owner steering) always wins. When
the worker sets `GOTMPDIR` for a Claude run, leaving that worker-managed leaf
under the run HOME in place is not a finding: the worker cleans it up, and the
plan need not move it, though a demonstrated effect of the plan's own use of it
is still judged. Incidental output that a tool or a canonical `task`
recipe writes to its own existing location, such as npm debug logs, is at most
a warning and alone never justifies REVISE or BLOCK, but only when repository
evidence shows the output is tool-managed and its location preserves
validation, isolation, credentials and cleanup; otherwise the ordinary rule
applies. A placement that affects one of those four, a placement that breaks an
explicit requirement, and the plan's own artifacts (logs it redirects, exports,
mutation copies) outside `.uzi/scratch/` stay errors.

Plan checkers also grade optional future-diagnostic advice (#5282): a finding
confined to explicitly optional advice about a diagnostic for a future run is
at most a warning and cannot by itself justify REVISE or BLOCK. If the plan
relies on that diagnostic to meet a requirement, treats it as verification, or
claims it was performed, the existing rules apply, and findings about
security, data integrity, credentials, isolation, or explicit owner and
repository constraints keep their existing grading. The round cap and the human
fallback are unchanged: a plan the checker never approves still reaches the
human gate or its existing fallback. This is an instruction; fewer revision
rounds are not measured.

Plan checkers grade missing command-level detail at most as a warning (#5313)
when the plan identifies the required check, the code under test, and the
outcome that distinguishes red from green. They are told not to require a
runnable shell recipe when the plan already specifies a sound check. Existing
grading applies when the plan can credit an unrelated failure, test the wrong
code, skip a required check, or violate an applicable constraint. This too is
an instruction with the gate unchanged; its effect on verdicts and revision
rounds is not measured.

This is a prompt contract: dispositions remain inside the exact candidate
digest as untrusted plan content, not authorization. It adds no fields, parser,
transport, history or authority. See [Code criteria guidance](#criteria-guidance)
for the separate code-check instructions.
Deterministic fixtures and mock tests do not prove model convergence; live
hosted/model attempts, cost and latency are unmeasured, with no universal
convergence guarantee. The [configuration notes](./configuration.md#cross-check-settings)
explain the bounded additional wait and lead revision cost.

### Coverage advice

The checker brief asks both families to enumerate requirements and acceptance
criteria from the supplied issue snapshot (`issue_title` and `issue_body`) and
repository PRDs linked by the issue. Plan-stage claims for both checker
families also carry the lead run's issue-comment snapshot (see
[Issue comments](#issue-comments)). The checker uses its existing read/search
tools within the current deadline and limits; it gains no URL fetching or
additional tools.

- An omitted or partly covered requirement is a `warning` with the mandatory
  summary prefix `Requirement gap:`.
- A requirement verifiable only on hosted, live or maintainer-only surfaces is
  `info` with the mandatory summary prefix `Coverage uncertainty:`.
- Missing, external, unreadable or oversized requirement sources get a
  `Coverage uncertainty:` note in the summary and are never treated as covered.
  Finding no defect does not establish that a requirement is covered.
- An omitted requirement stated by the issue as a safety, security or
  data-integrity constraint is an `error` defect, with no coverage prefix,
  requiring REVISE under the existing defect rules. A self-improvement
  candidate list has its own exception for unchosen candidates; see
  [Self-improvement candidate lists](#self-improvement-candidate-lists).

Every coverage item uses one of these prefixes; defects never use either.
Coverage alone never justifies REVISE or BLOCK. Defects come first within the
20-item cap; coverage fills spare space. The summary counts overflow with the
literal form `N coverage notes omitted` (replacing N with the count). Coverage
items and the omitted count never displace a defect. These are instruction
contracts, not a parser that rewrites verdicts or proof of model convergence.

On an approving verdict, both Claude and Codex leads receive every delivered
item, including noncoverage warning/info items, and the complete bounded
summary as nonce-fenced, untrusted, non-gating advice. A summary-only approval
is delivered too. Absent or null findings, or an empty summary with no items,
leave the implementation prompt unchanged.

The lead must verify suggestions against the issue, code and uzi rules,
decline conflicts and explain the decision, and keep existing permissions and
constraints. The approved canonical plan remains authoritative. An omitted
requirement may be implemented only within the issue's stated scope, with the
addition named in the PR description. Code cross-check reviews the
implementation **when enabled**; scope, permissions and canonical-plan
constraints apply independently of that opt-in. Advice requires no extra gate,
re-plan or revision round.

Delivery is best-effort and worker-local: approval notes are lost on reclaim.
When the dormant semantic human-gate path drops the checker approval, it also
drops this advice. Advice delivery adds no wire/API/schema fields, capability
or persistence. During mixed-worker rollout, an old lead drops approving findings;
an old checker supplies no new coverage account, and a new lead renders the
findings it receives. The code-stage revision prompt's bytes are unchanged
by that amendment; #3832 (2026-11-03) later appended a Code batching
clarification (see [Code cross-check](#code-cross-check)).
See the [dated ADR amendment](../adr/2149-cross-check.md#advisory-plan-coverage-amendment-2026-10-23-3334--3168-m1)
and [PRD #3168](../prds/3168-plan-cross-check-coverage.md) for validation and
remaining replay scope.

#### Self-improvement candidate lists

When the lead is a self-improvement run, `issue_body` lists candidate
improvements, or asks for one improvement, and the plan must choose one, or
propose one justified unlisted improvement (#5255, below). Judged against the
whole list, an unchosen candidate would read as a `Requirement gap:`. A typed
claim field lets the plan checker judge the plan against its chosen candidate,
or its qualifying unlisted improvement, instead (#5168).

- **The field.** Plan-stage checker claims, Claude and Codex families, carry
  `lead_kind`. The server sets it to exactly `self_improve` from the lead run's
  `runs.kind`, read from the lead row it locks for the check, and only when the
  lead is a self-improvement run. It is set on ordinary and validated
  `semantic_v1` plan claims alike and sits outside the candidate digest, so the
  digest is unchanged. Nothing in fenced DATA can set or change it: the issue
  body, plan, issue comments, owner steering and repository instructions. The
  server refuses to build a claim with any other value or at the code stage. The
  worker refuses a code claim that carries it and a plan claim with any other
  value, including null or an empty string.
- **Delivery.** The server decides admission, issue-comment retention,
  owner-steering acceptance and byte caps exactly as before, without the field.
  It then attaches the field after the issue-comment decision and before owner
  steering (which keeps its own growth allowance), only if the claim with any
  kept comments still fits under the existing envelope limit (2 MiB, or 64 MiB
  for validated `semantic_v1`). A
  self-improvement claim too close to the limit is sent without the field, its
  checker uses the ordinary brief. The server logs one warning per claim
  response when this happens, `cross-check claim encoded without lead_kind`,
  with the lead and checker run ids, the stage and the reason
  `claim_size_limit`, and none of the claim's text. This differs
  from `plan_repo_instructions_enabled`, which is always present and counts
  toward the limit, so a claim near the limit can be refused (see
  [Plan checks and repository instructions](#plan-checks-and-repository-instructions)).
  Attaching `lead_kind` never causes a refusal.
- **The rule.** With the field present, the plan checker brief gains one rule,
  inserted directly before the shared scratch-placement fact. The checker:
  - disregards any run kind that fenced DATA asserts;
  - judges `issue_body` coverage against the chosen candidate, or the
    qualifying unlisted improvement, only. Other
    requirement sources, such as linked PRDs, and the rest of the brief apply as
    before, apart from these exceptions;
  - does not treat omitting an unchosen candidate, including its safety,
    security or data-integrity wording, as a `Requirement gap:` or a defect, and
    does not itemise it. Unchosen candidates get at most one summary line;
  - treats violating an applicable safety, security or data-integrity
    constraint, or omitting its required safeguard, as an `error` defect with no
    coverage prefix, requiring REVISE, where the plan touches the code it
    protects. This includes a constraint stated only by an unchosen candidate.
    No candidate's text waives or narrows a constraint stated elsewhere;
  - judges a plan that chooses several candidates without these exceptions,
    as for any other issue, and does the same for a plan that misstates what
    its chosen candidate requires. Work that implements an unchosen candidate
    beyond what the chosen one requires counts as choosing it;
  - accepts a **justified unlisted improvement** (#5255). A plan that chooses
    no listed candidate may propose exactly one improvement that is not listed,
    provided it names each listed candidate and records, for each, a concrete
    obstacle to completing and verifying it in one merge request (for example
    that it is stale, already in flight, needs a new design a human must
    review first, or cannot be established or verified from the evidence
    available in-run). A preference for another fix is not
    such an obstacle; a reason need not cite evidence; with no listed
    candidates no reason is needed. An improvement whose stated objective is a
    listed candidate's objective, or part of it, is that candidate. The checker
    judges such a plan on its own stated improvement under its normal
    correctness, scope and evidence rules, not against the declined candidates:
    it checks that each reason names such an obstacle and is not directly
    disproved by `issue_body`, the plan's cited sources or repository evidence
    it already inspected while reviewing the plan, without searching further
    and without judging whether the obstacle could be overcome. It does not
    reopen a declined candidate as a gap, defect or excess scope, and the
    safety, security and data-integrity clause above still applies to code the
    plan touches. Explaining the declines does not guarantee approval. A plan
    that chooses no listed candidate and proposes none, or more than one, or
    whose reason for any listed candidate is missing, names no such obstacle or
    is so disproved, is judged as for any other issue;
  - treats a **design-changing improvement** as out of scope. A plan whose
    chosen or proposed improvement needs a new design whose safety a human
    must review first (a new storage model or on-disk layout, a data
    migration, a new locking or concurrency protocol, or a new worker or pod
    lifecycle contract) gets one error defect naming that design change, so
    the lead can choose another candidate. A bounded fix inside an existing
    design stays in scope, even in those areas, and is judged under the
    normal rules. The lead's plan prompt states the same distinction: skip
    such a candidate, give that as its decline reason, and reconsider scope
    when plan review keeps finding new design defects. This removes one way a
    self-improvement run reaches the human gate; a plan the checker does not
    approve still parks for a human.
- **Unchanged.** This rule leaves the plan brief for every other lead kind
  (issue, prompt, CI fix, MR rework), and for a claim without the field,
  byte-for-byte unchanged; tests pin it by sha256 for both tool families
  (re-baselined for #5203, #5238, #5282 and #5313). The field is
  stripped from the candidate JSON the model reads. The code-stage checker
  brief, the dormant semantic coverage reviewer, verdict parsing, the round cap,
  the human gate and the lead's prompts are unchanged by this rule, except
  that #5255 added one unlisted-improvement paragraph, stating the same rule,
  to the self-improvement lead's plan prompt on both harnesses, and #5268 then
  moved the Codex self-improvement lead onto the shared self-improvement plan
  prompt that the Claude lead uses (the same directive, standing rules and
  fenced recommendations; the Claude prompt bytes did not change, and Codex
  appends its own subagent roster line); every other lead prompt is
  byte-identical. (#5203 later
  added one smallest-remedy line to every plan brief and to the lead's automatic
  plan revision prompt, #5238 one decline-addressed line to every plan
  brief, #5282 one optional-diagnostic grading line to every plan brief, and
  #5313 one command-detail grading line to every plan brief; see
  [Automatic plan revision contract](#automatic-plan-revision-contract).)
- **Mixed versions.** A claim whose lead is not a self-improvement run, and any
  code claim, never carries the field, so this rule never changes those prompts
  on old or new workers. A worker image without this change does not recognise
  the field on a self-improvement claim: the image each stable release from v0.86.0 on
  pins (v0.86.0, the first stable release with a cross-check runner, pins worker
  image `0.86.0-rc.32`) and every later image up to this change. Such a worker
  uses the ordinary brief, and the field is visible in the candidate DATA the
  model reads, as `"lead_kind":"self_improve"`; the whole-list coverage rule
  still applies there. Stable releases before v0.86.0 run no checker. A new
  worker on an older API receives no field and uses the ordinary brief. A
  plan proposing a justified unlisted improvement (#5255) is still judged
  against the whole list, for two different reasons. A worker with #5168 but
  without #5255 recognises the field but applies the #5168 rule, which gives a
  plan choosing no candidate the ordinary judgement. A worker without #5168, a
  new worker on an older API, or a claim too large to carry the field gets the
  ordinary brief. The lead's paragraph warns that a checker on an older worker,
  or one whose claim was too large, may still judge against the whole list.
- **Known limits, not fixed here.** The code-stage checker brief (see
  [Code cross-check](#code-cross-check)) can still raise unchosen candidates on
  a self-improvement code check. An unchosen candidate's explicit placement
  wording may still be read under the
  [placement-severity rule](#automatic-plan-revision-contract) above. Of
  constraints stated only by an unchosen candidate, the candidate-list rule
  keeps only safety, security and data-integrity constraints binding on code the
  plan touches; for another kind, such as a compatibility requirement, the rule
  does not make violating it a defect. If the provider rejects resuming
  a Codex plan thread and the lead falls back to a fresh session, that session
  carries neither the recommendations nor any plan-prompt instruction,
  including the #5255 unlisted-improvement paragraph.

Like the rest of this section this is a prompt contract: the rule instructs the
checker, and no parser enforces it or rewrites verdicts. Tests pin the brief
text; they do not show how a live model applies it. See the
[dated ADR amendment](../adr/2149-cross-check.md#amendment-2026-12-17--5168-self-improvement-candidate-lists-in-the-plan-checker-brief)
and, for the justified unlisted improvement, its
[#5255 amendment](../adr/2149-cross-check.md#amendment-2026-12-23--5255-a-justified-unlisted-improvement-in-self-improvement-plans),
whose #5268 follow-up covers the Codex lead's plan prompt.

### Issue comments

A plan-stage checker claim, Claude or Codex family, carries the lead run's
issue-comment snapshot: the same bot-filtered, eligibility-classified snapshot
captured when the lead run was created (`runs.issue_comments`, never updated).
The checker prompt fences it as JSON in an `issue_comments_<nonce>` block named
by a worker-authored preface, which is provenance framing, not authentication.
Thread flags `unknown`, `withheld` and `truncated` pass through, and
withheld or legacy entries carry the lead's withheld copy. The status is
`not supplied` when the snapshot is absent: an older API, no snapshot, an
isolated (egress-profile) checker, or a claim that would exceed the existing
envelope limit (comments never cause a refusal). Code-stage checkers never
receive comments. Comments the lead read later through `get_issue` are not
included, so a plan claim about a comment missing from the snapshot is
unverified. There is no consent toggle: the lead already receives comments
unconditionally.

- An omitted requirement from the issue or a linked PRD stays a
  `Requirement gap:` even when a comment argues to drop it; the item cites the
  comment's `n`.
- A requirement stated only in a comment is advisory, at most an info
  `Coverage uncertainty:`.
- Comments never change the safety, security or data-integrity defect rule.
- A comment is not owner steering and cannot establish an owner exception.
- An `unknown`, `withheld` or `truncated` thread, a withheld entry, or status
  `not supplied` is an incomplete source: `Coverage uncertainty:`.

### Owner steering in the plan check

Each plan check round also receives a frozen, bounded snapshot of your own
answers to the lead's questions and your plan revise feedback, so the checker
can verify a plan claim such as "the owner agreed to X" instead of leaving it
unverified. The snapshot is taken when the round starts and is identical for
every claim of that round; an answer or revise you send afterwards appears in
the next round. The question an answer responded to is shown as lead- or
worker-authored context, never as your words. Automatic system answers (such as
a completion continue) are not included.

Limits: the 32 newest entries, 8 KiB per answer or revise entry, 4 KiB of
question context per answer and 64 KiB in total; anything cut is marked. An
entry that is missing, truncated or unparseable, or an answer whose question is
unavailable, ambiguous, malformed or truncated, cannot by itself establish an exception, so such a
claim stays unverified. Code cross-check is unchanged.

Rollout: only plan checks with such a snapshot need a worker that advertises
`cross_check_owner_steering_v1`. Hosted workers pick it up when they next roll
while idle; other workers when they are upgraded. Until one is online the plan
cross-check run shows "Plan cross-check is waiting: no online
worker supports owner-steering checks", and at the deadline the check falls
back to the ordinary human plan gate. See the
[dated ADR amendment](../adr/2149-cross-check.md#amendment-2026-11-03--3841-owner-steering-in-plan-checker-input).

## Checked before your review

With **Plan cross-check** enabled, a run that is not auto-approved is checked
before its first human plan gate. The run snapshots this mode when it is
created, from your setting at that moment: it covers issue, prompt and CI fix
runs, not seeded plans, gateless kinds or isolated-lane runs. A run is
required (auto-approved), checked before your review, or neither, never two.
Runs created before the upgrade, and runs created with the setting off, keep
their current behavior.

**The loop.** The lead submits its plan, the opposite family checks it
(Claude lead on Codex, Codex lead on Claude), and changes requested go back to
the lead automatically under the same rules as the
[required check](#2-wait-for-the-checked-plan): the same revision budget
(`PLAN_CROSS_CHECK_MAX_REVISIONS`), a fresh deadline per candidate, the same
cross-check lane, and the lead's
[Cross-check dispositions](#automatic-plan-revision-contract) section. No new
setting or budget applies, and the automatic rounds do not spend your human
revision allowance.

**The difference is the end.** Whatever the final verdict, including APPROVE,
the run stops at the human gate on the latest candidate and does not
implement. A checker APPROVE is evidence for you, never an implementation
grant: implementation starts only when you approve the plan shown at the gate.
The server enforces this where approval is decided, and a database trigger
refuses the move from `awaiting_approval` to `running` for a checked-before-
review run without a current approval bound to the presented plan. You approve,
request changes or reject exactly as for any plan.

**Outcomes at the gate.** The gate typically shows one of these results, with
any findings:

| Result | Meaning |
|--------|---------|
| Passed after N rounds | The latest check approved the current plan. |
| Changes requested | The latest check asked for changes and no later round completed. |
| Blocked | The checker returned BLOCK. |
| Revisions exhausted | The automatic budget ran out. |
| Timed out | The verdict or checker-model deadline passed. |
| Interrupted | The attempt was interrupted before a verdict was bound to the presented plan. |
| Unavailable | The checker could not start, failed, or gave no usable verdict. |
| Unavailable, not supported on this worker | The lead's worker lacks the capability (see the version matrix below). |
| Not checked | No check row exists for this plan. |
| Checked an earlier version of this plan | You requested changes after a check; the check is historical and certifies nothing about the revised plan. |
| Outcome unavailable | The recorded rows are inconsistent with a pass, so none is claimed. |

A failed check never parks the run: it presents the gate with the reason. Web,
CLI and Slack apply the same rule for **passed**: the gate carries no reason,
the latest check approved, and that check is of the current plan. The run
page additionally checks that the last listed round agrees, and shows
**Outcome unavailable** instead when it does not. After you
request changes, the earlier check is historical (**Earlier-plan evidence**)
and does not certify the revised plan; no new check runs (ADR-2149 and PRD
#2149 D16 are unchanged).

**Every round, not only the last.** The run page and `uzi run get` list up to
five rounds, the server's per-run cap (for any plan cross-check with recorded
rounds, auto-approved runs included): each round's verdict and findings,
with the lead's response beside them. The response is the "Cross-check
dispositions" section of the **next** round's candidate, capped at 8 KiB, and
is labelled as the lead's unverified claims: nothing infers that a finding was
addressed, and dispositions never gate approval. The response state is one of
`reported`, `truncated`, `not_reported`, `unknown` (the next plan was too long
to search), `replanned_after_interruption`, `reported_in_presented_plan` (the
presented plan, not a checked candidate, held the section) or
`no_following_candidate`. The section may also carry entries for older rounds,
because a later plan's section is not limited to the preceding check. While a
check runs, the run page shows that it is in progress with its deadline, and
between rounds that the lead is revising. Findings stay fenced as untrusted,
possibly wrong advice. Slack shows one result line and no findings.

**Version matrix.** The mode needs a worker advertising `cross_check_gated_v1`.

| API | Worker | Behavior |
|-----|--------|----------|
| New | New | The loop runs before the first gate. |
| New | Old | An ordinary gate opens at once; the server records the check as unavailable, "not supported on this worker" (`worker_unsupported`), because an old worker cannot report a new outcome. |
| Old | New | The worker never submits a check and presents an ordinary gate. |
| Old | Old | Today's behavior. |

A Codex lead's gated check also needs `cross_check_codex_lead_v1`, as for the
required check.

**How long the gate can take.** The first gate waits for the loop. With the
defaults the checker waiting is at most 5 candidates x 30 minutes (2 h 30 min);
at the 2-hour maximum `PLAN_CROSS_CHECK_TIMEOUT` it is at most 10 hours; the
timeout is shorter on installations with a short `RUN_TIMEOUT`. The lead's own
revision turns add to this and are charged to the run as usual. This is an
upper bound, not a promised gate time. The lead keeps its worker slot while it
waits, and pending time is excluded from its wall budget as for the required
check. See [Configuration](./configuration.md#cross-check-settings).

**Recovery.** A reclaimed lead retries the same check without creating a second
checker run or renewing its deadline. If custody is lost while a check is
pending, the check ends and the gate opens as interrupted or timed out, with no
new round and no new deadline. A decided REVISE can still start a new round,
and an unpresented APPROVE shows as interrupted. A gate that was already
presented never re-runs the check.

[CLI](./cli.md#plan-cross-check-evidence) shows the mode, rounds and deadline
rows.

## 3. Read the evidence and decide

Open the run to see distinct rounds in the feed, the current gate reason,
checked-candidate outcome,
findings, checker-run link, recorded model/effort, each field's source
(`pin`, `worker default`, or `cross-check default` for an unpinned effort) and
reported tokens/cost. Missing legacy sources
stay unknown; later settings changes do not rewrite historical evidence.
Unknown or inconsistent outcomes show **Outcome unavailable**. Findings use
hardened Markdown with a display cap of 16,384 source characters and 20 items;
omitted text is disclosed. Missing or unreported cost shows unavailable;
legacy `subscription` usage shows **No estimate**. Priced Codex checks use
uzi's pinned Standard table in either auth mode: API-equivalent cost is a
comparison, not a bill. See [run cost](./run-cost.md#metered-subscription-and-unreported-cost).
After a human revision,
**Earlier-plan evidence** does not certify the current plan. Approve, request
changes or reject the plan shown at the current gate; the original check stays
as history, without an automatic new checker round. If the lead asks you a
question while working your requested changes, your answer returns the run to
the plan gate; it never approves the plan, and the revised plan is shown at
the next gate.

[CLI](./cli.md#plan-cross-check-evidence) shows the reason and findings;
[Slack](./slack.md#using-it) shows the reason without findings.

## Codex Plan verdict output

The Codex Plan checker requests a JSON verdict using the expected schema.
The worker still validates the complete final text: prose, Markdown fences,
invalid verdicts and results over the UTF-8 byte caps fail as malformed. The
schema does not replace those checks or add retries, rounds or fallback.
Code checks keep their own verdict format, and the Claude policy below is unchanged. See
[ADR-2149's #4103 amendment](../adr/2149-cross-check.md#amendment-2026-11-09--4103-codex-plan-output-schema)
for the evidence and pending hosted owner acceptance.

**Tool budget.** The Codex Plan and Code checkers may each make 200 Read
and Search calls, and their instructions say so. The result of the call that
leaves 20 calls tells the checker to stop exploring and give its verdict. Its
first request past the 200th is refused without running, and the checker
then has up to five
minutes to return its verdict from what it has already read; that verdict
goes through the same validation as any other, so an incomplete one still
fails as `no_complete_verdict`. Another valid tool request after the
refusal, the connection closing before a verdict, or the end of those five
minutes fails the check as `tool_budget_exceeded`; a malformed or foreign
tool request and a protocol error keep their own failures, so a foreign tool
request arriving as the 201st call fails as that error, not as
`tool_budget_exceeded`. Eval grading keeps the plain cap: its 201st call fails
at once.

## Claude checker isolation

The Claude checker's repository access tools are `Read`, `Grep` and `Glob`: no
shell, web, nested-agent or write tools, and no repository settings, plugins,
skills or MCP servers. Besides those it has only the SDK's end-turn
`StructuredOutput` tool, which returns its final verdict and touches no files or
network. When that verdict does not match the expected schema, the SDK re-asks
within the same session (up to five attempts, same turn limit, deadline and
usage); if those retries are exhausted the check fails as malformed. A verdict
that matches the schema but fails uzi's other verdict checks (size caps,
duplicate finding ids and the like) is not retried and also fails as malformed.
A checker on a [Claude model provider](#checks-on-a-claude-model-provider) requests
no structured output, so it has no `StructuredOutput` tool and no re-ask: its
verdict is its plain result text, screened for your provider key first, and a
verdict that fails uzi's verdict checks fails the check as malformed. Its code
stage keeps the same tool budget. It runs with an isolated environment holding only
its one credential, your Anthropic token or, on a provider, your provider key (a
Codex checker holds only Codex credentials), as the worker's runner user.
Direct reads are limited to its own checkout, plus its own SDK spill files for
oversized tool output. Glob and Grep patterns that are absolute, home-relative
or have a `..` path segment in any brace expansion are denied, as are patterns
with a backslash, unbalanced braces, or too many braces or expansions. That
pattern check is defense in depth; the runner user's operating-system
permissions are the boundary. See
[worker setup](./worker-setup.md#run-artifacts-and-the-sandbox) for the
tool-path policy and the [architecture](../ARCHITECTURE.md#plan-cross-check).

## Checker activity

A Plan or Code checker run records which repository paths it read and
searched, so a clean verdict can be judged against how much the checker
looked at. Both families and both stages record it. The record is bounded
telemetry: it never changes the verdict, and a failure to record it does not
fail the check.

**What an event holds**

- A **read** records the checkout-relative path and the inclusive line range
  returned, when known.
- A **search** records the scope path (`.` for the whole checkout) and a match
  count. A truncated count shows as `N+`. For the Codex checker this also
  covers a search that stopped at its time, operation, directory, entry or byte
  ceiling, or skipped a file that changed while it was being read: the matches found so far are kept, the
  coverage is incomplete, and `0+` is not evidence that the text is absent.
  A Claude-checker search that returns matching lines rather than a count or
  file names records no count unless nothing matched, because its line total
  includes context lines.
- Never the search query, glob or pattern, tool arguments or file contents.
- An attempt outside the checkout is recorded as a category with no path:
  `outside checkout`. `policy` covers a path the recorder refuses to show
  (it carries control or bidirectional characters, or is over 512 bytes). It
  also covers a Codex policy denial (`E_DENIED`, `denied_tool` or
  `unknown_tool`), which can name a path inside the checkout.
  `tool output` is any path under the checker's own HOME directory, for both
  families (in practice the Claude SDK spill file for oversized tool output);
  its path is not shown either.
- Every event has an outcome: `ok`, `denied`, `oversize`, `limit` or `error`.
  The Codex checker reports `oversize` for the helper's oversize code. The
  Claude checker never reports `oversize`. A Claude call refused by the
  code-stage tool budget ends the session and fails the check
  (`confinement_failed`). The refused call is `limit` if its tool result
  arrives before the abort; otherwise it stays **unsettled** (see below).

**Caps.** A check records at most 200 events; further settled calls are
counted in `dropped` but still counted in the summary totals. At most 256
calls are tracked in flight, and a call id must be 1 to 128 bytes. A call the
recorder cannot track (a non-string or out-of-range id, or one past the
in-flight cap) is counted `untracked`; a call that never got a result by the
end of the session is counted `unsettled`.

**Marker and summary.** The runner emits a `check_activity_start` marker when
the checker run begins and one `check_activity_summary` when the session ends.
The summary carries the family, stage, per-outcome counts for reads and
searches, `dropped`, `untracked`, `unsettled` and `complete`. `complete` is true
only when the start marker was emitted, the checker's model session started
(the Claude session's init frame arrived, or the Codex turn start was
confirmed) and the check then ended (normally, or by failure or timeout), no
begun call is unsettled and none was untracked. A check that ends before its
model session starts (for example an invalid claim, an expired deadline, a
clone failure, a missing credential, an invalid pinned effort, a provider that
fails to start or authenticate, or a pinned model rejected at turn start)
reports `incomplete`, never "0 reads, 0 searches, 0 dropped, complete".
`dropped` does not affect `complete`: a
dropped event is still counted in the totals.

### Where it shows

- **Checker run page.** The run page of a checker child shows a
  **Checker activity** line, and the feed lists each event as plain text (for
  example `read api/x.go L1-200 · ok` or `search api/internal/forge · 3 matches
  · ok`).
- **`uzi run logs <checker>`** prints the same rows. See
  [CLI](./cli.md#checker-activity).
- **`uzi run get <checker>`** prints one `ACTIVITY` row with the summary.

The line reads `4 reads, 0 searches, 0 dropped, complete` (or `incomplete`, per the summary's `complete` flag) once the summary for
the run's current attempt has arrived. Before then, or when it never arrives:

| Line | Meaning |
|------|---------|
| `activity capture in progress` | The run is not finished and the current attempt has emitted its start marker. |
| `activity capture incomplete` | The run finished with a marker but no summary for the current attempt. |
| `activity capture unavailable` | The run started and finished but the current attempt emitted no marker. A missing marker does not prove an older worker; it can also mean capture failed early. |
| `earlier attempt (generation N): ...` | A reclaimed checker's earlier attempt left a summary. It is labelled as that attempt's, and shown after the current state. A newer generation than the run reports is ignored. |
| `historical; current capture unknown: ...` | The API predates the run's `claim_generation` field, so the newest summary cannot be bound to the current attempt. |

### Provider error class

When a Claude checker fails on a provider error the SDK classified as one of
its typed values (`authentication_failed`, `oauth_org_not_allowed`,
`account_on_hold`, `verification_required`, `billing_error`, `rate_limit`,
`overloaded`, `invalid_request`, `model_not_found`, `server_error`, `unknown`,
`max_output_tokens`, `cloud_credential_error`), it records the fixed
diagnostic "Cross-check incomplete: provider reported an error." with the
`provider_error` code, and the diagnostic and the worker's warning also carry
that value as `provider_class`. An assistant error outside this set stays an
unclassified `unknown_execution_error`, and a pinned model rejected with
`model_not_found` before the model has produced any content makes the checker
unavailable instead. The checker run page and `uzi run logs` show the class
after the text, for example `(provider class: rate_limit)`, and
`uzi run logs --json` keeps it in the payload. The field goes through the same
secret redaction as every other diagnostic field: in the unlikely case a
registered secret matches all or part of a class name, the value is masked,
and the run page and `uzi run logs` then show the text alone (the worker's
warning line may instead be withheld). Only these pinned values are ever
displayed, never provider text. Codex checkers and every other code carry no
`provider_class`, and older diagnostics without it display as before.

### Rolling out activity

- Web and CLI releases that predate this feature show an unknown activity
  event as `status: <event>` (web) or as the raw payload JSON row, sanitized
  and capped (CLI `uzi run logs`), so a worker that rolls out first is
  harmless.
- A checker on an older worker records nothing, so a finished check shows
  `activity capture unavailable`, never "read nothing".
- Activity and usage frames now share one batched channel, which is closed
  before the terminal state is posted. A usage frame that is not delivered
  still fails the check with `model_error`. A tombstoned or still-buffered
  activity frame does not by itself (though a usage frame queued behind it is
  then undelivered too), but a channel breaker trip (for example a fatal API
  rejection of any batch, or no usable outbox while the API is unreachable) or a
  tombstone-set overflow fails a would-be success with `model_error`
  whichever frame caused it. A usage post that fails transiently and is later
  delivered does not fail the check. A usage frame that was written to the
  worker's outbox (the API was unreachable) never counts as delivered, even
  after the outbox drains, because a replay can deliver a dropped-message
  marker in its place: a would-be success fails `model_error`.
- A Codex checker also posts bounded cumulative usage checkpoints (event
  `codex_usage_checkpoint`) while it holds its claim, so usage observed before
  a server-side expiry, supersession or cancellation is recorded in run usage
  (Spend, analytics and the lead's cross-check summary). The recorded usage of
  an expired or cancelled check is a lower bound: only frames committed before
  the claim was released count, with no fixed bound on what is missing.
  Checkpoints are sent only on a healthy, idle message channel once the leg's
  init frame is delivered, and stay off for the rest of the leg after the
  channel spills to the outbox.
- Checkpoint delivery does not change the verdict: an undelivered checkpoint
  alone never fails a check, while an undelivered init or final usage
  frame (or a channel breaker trip) still fails the check as described above. If the API rejects a checkpoint (413,
  or a permanent 400/422) in a batch with a required frame behind it, the
  checkpoint is replaced by a same-sequence marker so the required frames still
  deliver. A lone rejected checkpoint with nothing behind it stays undelivered
  and is retried with backoff until the next frame or close.
- Known residuals: if the API also permanently rejects that replacement marker,
  the channel's breaker trips and the check fails even if the required frame
  alone would have been accepted. A superseded checker may retry a held
  checkpoint at backoff until it closes; every such write is refused by the
  claim fence.
- Mixed versions: an older API ignores checkpoints (no usage is recorded from
  them), and an older CLI prints them as raw rows. Deploy the API before
  workers.
- The run page's usage panel does not fold `codex_usage_checkpoint` events. Its
  totals come from result frames plus the existing accounting-only frames
  (`progress_note`, `summary_usage`, `codex_response_usage`) and per-call
  assistant usage, so a checker cancelled with only checkpoints recorded can
  show usage in Spend and analytics while its own run page shows no usage
  panel. Ordinary Codex, CI-fix and Claude runs are unchanged.
- Activity lands on the checker child run, not the lead. The lead's
  stalled-health warning during a code-check wait is unchanged.

## Checks on a Codex model provider

A Claude lead's plan or code checker runs on your selected, usable Codex
[model provider](./providers.md#cross-check-on-a-codex-provider) when you have
one, frozen when the checker is created, with no vendor fallback. A selected
Codex source that is unusable makes the check unavailable instead of spending
your vendor Codex credential: the plan takes the human gate and the code stage
records the checker as unavailable with no verdict. With no Codex source, the
Codex checker runs on your vendor Codex credential, including for a lead bound
to a Claude provider and for an owner with a Claude source (#4762); that sends
the lead's plan and diff to vendor OpenAI even when you selected a Claude
provider source. The worker capability this needs is listed on the providers
page. A Codex lead's Claude checker has its own section,
[Checks on a Claude model provider](#checks-on-a-claude-model-provider). One
consequence to know:

- Gateway models are mapped, so a different checker family does not prove a
  different model. On an auto-approved run, an unavailable check sends the plan
  to the human gate. If your Codex gateway maps its model to the same target as
  your lead, change one side so the models differ: pin the Codex cell under
  [Settings → Models → Cross-check](./configuration.md#plan-cross-check-model-and-effort-pins)
  to another key of the Codex provider's model map that maps to a different target, or change the
  lead's model (a vendor lead: a model whose id differs from the gateway's target; a lead on a Claude
  provider: another key of its own provider's map with a different target). A Codex cell pinned to a
  model that is not a key of the Codex provider's model map makes the check unavailable. The Claude
  cell does not affect this guard for a Codex checker.

A granted user can select a [Codex organization key](./providers.md#organization-key) for a
Codex lead or checker. A Codex checker that freezes it requires `codex_provider_operator_v1` in
addition to the Codex provider and checker capabilities. Without it on the lead worker a code
check is unavailable. A plan check waits until its deadline, then takes the human gate. A
revoked grant makes the check unavailable without vendor fallback. The same-model guard also
applies to a Codex organization-funded lead beside a Claude checker.

### The same-model guard

When either side of a check is bound to a provider, the server compares the
models before delivering any credential. It covers a Codex checker and a Claude
checker alike:

- **Lead side.** A Claude lead on a provider is identified by the model it
  requested, resolved through the provider's frozen model map. A Codex lead on a
  provider is identified by the model it reported sending, which is its slot's
  mapped model, and that report counts only if it equals some entry's mapped
  model in the frozen map: a value no entry maps to, or no report, is
  unresolved (a key name counts only when it equals some entry's mapped model),
  and the key-or-default rule is not applied to it. A vendor lead
  is identified by the model its CLI reported, else the model it requested. All
  come from the lead's reported configuration for the check's own generation and
  phase (the highest-numbered record).
- **Checker side.** The checker's resolved model, through its provider's frozen
  map, and the gateway host. A vendor checker (a Codex checker with no Codex
  source, a Claude checker with no Claude source) is its resolved model id
  alone, with no host; a vendor side with no model at all is unresolved.
- **Comparison.** Exact string equality on model IDs. The same ID is the same
  model; two provider-bound sides also need the same gateway host to match; with only
  one provider-bound side (a Claude-provider lead and a vendor Codex checker, or
  a Codex-provider lead and a vendor Claude checker) the model ID alone decides.
  If either side cannot be resolved, the check is unavailable. A check with no
  provider on either side (a vendor Claude lead and a vendor Codex checker, or a
  vendor Codex lead and a vendor Claude checker) reads nothing extra.
- **Result.** A match or an unresolved side decides the check unavailable
  (plan: human gate; code: no verdict), and no credential is delivered. The
  reason is not shown beyond that; no new gate reason exists. Unknown identity
  is never treated as independence.

A vendor Claude checker beside a Codex provider lead has no model when there is
no Claude pin under
[Settings → Models → Cross-check](./configuration.md#plan-cross-check-model-and-effort-pins),
no Claude worker default and no lead template model; that check is then always
unavailable. Pin the Claude cell to the full model ID.

Accepted limits:

- **Aliases.** A vendor alias is not an exact match for a mapped ID. A vendor
  lead that requested `opus` and reported nothing else can pass as independent
  of a checker whose target equals that alias's canonical ID. Likewise a vendor
  Claude checker pinned to an alias such as `opus` is compared as that string,
  so pin the full model ID, the one equal to a gateway's mapped model you want
  caught. Different names do not prove independence, and uzi keeps no alias
  catalog.
- **Case and hosts.** IDs compare case-sensitively. Two gateways on different
  hosts always count as different models, even for the same model ID.
- **Best-effort evidence.** The lead's configuration record is reported by the
  worker and is best-effort. A missing record fails the check closed
  (unavailable). A later record that was dropped leaves the guard judging an
  earlier one, and a truncation record (the worker's per-phase entry budget ran
out, so the last record carries the latest known values) is used as it stands. A
  resumed generation with no plan-phase record is unavailable at the plan
  stage, and the code stage sees only the generation that submitted the code.
  The records come from your own worker and are trusted like the claim itself.

## Checks on a Claude model provider

A Codex lead's plan or code checker is a Claude checker. When you have a
selected, usable Claude [model provider](./providers.md#cross-check-on-a-claude-provider)
(your own, an admin-shared definition, or an organization-funded one you are
granted), it runs on that provider, frozen when the checker is created, with
your provider key and no Anthropic token, whatever the lead itself runs on
(#4322 M2). With no Claude source it uses your Anthropic token as before beside
a vendor Codex lead; beside a Codex provider lead that pair is new, because a
Claude checker was refused for a provider-bound lead before #4322 M2. A
selected Claude source that is unusable makes the check unavailable instead of
spending your Anthropic token: the plan takes the human gate and the code stage
records the checker as unavailable with no verdict. These pairs run, at both
stages:

| Lead | Checker | When |
|---|---|---|
| Vendor Codex | Claude provider | A Claude source is selected |
| Codex provider | Claude provider | Both sources are selected |
| Codex provider | Vendor Claude (your Anthropic token) | A Codex source and no Claude source |

- **Model.** The checker's model is resolved through the provider's map (an
  alias key or a mapped model ID); one that is not in the map makes the check
  unavailable.
- **Same-model guard.** It compares the two models before any credential is
  delivered, as [above](#the-same-model-guard).
- **Plain verdict.** The checker asks for no structured output, so a verdict
  that fails the verdict checks is not re-asked (see
  [Claude checker isolation](#claude-checker-isolation)).
- **Revocation.** A key rotated, disabled or deleted while the checker is
  queued, a destination removed from the allowlist, or an organization grant
  revoked decides the check unavailable, at the claim or at its final re-check;
  the checker is never parked for you to resume.
- **Workers.** A provider-bound Claude checker needs a worker advertising
  `claude_provider_checker_v1`. The capability and the rollout order are on the
  [providers page](./providers.md#cross-check-on-a-claude-provider).

Hosted acceptance with a real gateway is pending and not verified here (#4473).

## Provider-bound checks and your key

A check whose checker runs on a model provider (Claude or Codex, plan or code
stage) holds your provider key in the worker while the checker's output comes
back. The worker screens what leaves the check for that key, and fails the check
instead of delivering a result it cannot show is clear of it. A vendor check and
eval grading are unchanged.

- **Masked.** A literal key in the verdict is delivered masked. That covers the
  key's JSON-escaped, `\/`, HTML-safe and percent-encoded spellings, and a
  spelling split inside one string by format characters (such as a zero-width
  space), DEL or a C1 control character.
- **Fails closed.** The check fails, with no verdict delivered, when the verdict
  has a duplicate JSON member or a structure past its size or nesting bound
  (malformed), or when a key is still readable after masking, including one
  written with escapes inside a member name or value, or when masking itself
  produces a key. A key split by a control character below U+0020 or an ANSI
  sequence fails the check too: written as a JSON escape it is still readable after masking, and
  written as a raw character below U+0020 the verdict is invalid JSON
  (malformed). A final key check runs at the point each of the verdict, the
  run messages, the usage checkpoints and the log lines leaves the worker.
- **Claude CLI output is scanned first.** For a Claude provider checker, the
  CLI's output is scanned structurally before the SDK parses each line. A line
  over 4 MiB, nested deeper than 64 levels, holding more than 65,536 values or
  holding a raw U+2028 or U+2029 is refused, and so is a result or init event
  past its size or nesting bound.
- **The check's own log lines are written ASCII-only**: a character past U+007F
  is written as a `\u` escape. The terminal outbox, the git cache and other runs
  log through the worker's base logger and are not.
- **A fixed diagnostic, never the key.** The checker run records one of these:
  `provider_redaction_withheld`, `provider_key_residual`,
  `provider_frame_bound` and `provider_stdout_refused` for a failed check, and
  `provider_key_shape` for an unavailable one. A key found in a message, a
  usage checkpoint, a log line or the verdict body at delivery fails the check
  with `provider_key_sink`, but that is raised after the check's message channel
  has closed, so the run records only `model_error` and the code appears in the
  worker's log.
- **Key shape is refused up front.** A key made only of number characters or
  holding a quote, a backslash, a comma, a colon, a bracket or a brace makes the
  check unavailable (`provider_key_shape`) before any model or gateway request.
  Settings, the admin page and `uzi provider test` warn when such a key is saved
  or tested. See [The key](./providers.md#the-key) for the exact rule and how to
  replace the key.

Not covered, by design:

- A key split across two string tokens, split by visible characters, or split by
  invisible characters other than control and format characters.
- A key nested in another encoding, such as base64.
- Text a reader's viewer renders: the web's Markdown decodes a backslash escape
  such as `\_`, a character reference such as `&#45;` and emphasis, so text with
  no form of the key can be shown as one.

A worker released before #4322 M2 already masks the exact key forms in a
Codex provider check's verdict, run messages and log lines, but runs it without the fail-closed checks above
(duplicate and bound checks, residual or reconstructed keys, the message,
checkpoint and log sinks) and without the key-shape rule until it is upgraded.

## Rolling out Codex-lead checks

Deploy the api and its migration before the workers. A new api adds
`plan_cross_check_codex_lead` to a Codex lead's claim. A new worker that does
not receive it (an older api) does not submit the check and parks the lead at
the human gate with `plan cross-check: not yet supported for a Codex lead`
(`codex_lead_unsupported`), the same park as a Codex lead on an older worker,
until the api is upgraded. A worker with `WORKER_CROSS_CHECK_SLOTS=0`
(hosted: `UZI_WORKER_CROSS_CHECK_SLOTS=0`) takes no checker children; if no
other worker of the user can, the check waits until its deadline and the lead
takes the human gate, for either family (see
[cross-check slots](./worker-setup.md#cross-check-slots)). Migration 00314
allows Claude checker runs; its Down
deletes Claude checker runs but keeps the check history, with the checker run
link empty. Run the Down only with the new api stopped. With ephemeral workers
off, the settings toggle warns when no online worker can run the checker,
including when none advertises `cross_check_codex_lead_v1`.

## Rolling back Plan cross-check before the human gate

Migrations 00394 and 00395 add the `runs.plan_cross_check_gated` column, a mode
CHECK, the `worker_unsupported` gate reason and the trigger
`enforce_gated_plan_approval`. An older api does not know the trigger's
contract, so a run that is checked before your review must not be in flight
when you roll back. The api is a single `Recreate` instance, so stop it before
you check. Turning off a user's **Plan cross-check** setting is not an
admission barrier: it affects only runs created afterwards.

1. **Drain.** While the current api still runs, let every checked-before-review
   run reach a terminal state (`completed`, `failed` or `cancelled`): approve,
   reject or cancel them, and wait for in-flight loops to reach their gate.
2. **Stop the upgraded api and keep it stopped** (compose: `docker compose stop
   api`; Helm: scale the api Deployment to 0).
3. **Run the drain check** against the database:

   ```sh
   psql -v ON_ERROR_STOP=1 -1 -f scripts/gated-cross-check-drain-check.sql "$DATABASE_URL"
   ```

   It writes nothing. If it reports any non-terminal run, **abort**: run no
   Down, start no older api. Restart the current api, finish or cancel those
   runs, and restart from step 1.
4. **Roll back the schema or only the binary.** For a schema rollback, run goose
   down to 00393; the Down of 00395 and of 00394 each repeat the same guard
   (a refusal means abort), and 00394's Down remaps `worker_unsupported` to
   `checker_unavailable`, restores the earlier reason list, and drops the
   trigger, its function, the mode CHECK and the column. For a binary-only
   downgrade, skip the Down: step 3 is the admission check.
5. **Deploy and start the older api.**

The guard locks `runs` (`SHARE ROW EXCLUSIVE`) with a 5-second lock timeout and
refuses while any `plan_cross_check_gated` run is not terminal. A test keeps the
script and the two Down guards identical. No hosted rollback rehearsal has been
run; see [PRD #3708](../prds/3708-gated-plan-cross-check.md) for the pending live
acceptance. See also the [deploy runbook](../deploy/README.md).

## Semantic contract profile (dormant)

**Dormant.** Production enrollment is off and not planned (#1231 was closed not planned;
any future activation needs a new approved design), no production code creates a
semantic run and only tests inject the path. A real run uses the *structural*
profile described everywhere else on this page.

| Profile | Behavior |
|---|---|
| Structural (legacy, today) | The frozen milestone checklist and exact-head permit. No source-coverage review: zero coverage model calls. |
| Semantic (dormant) | Adds server-issued criterion IDs of kind `worker` or `maintainer`, and an independent coverage review that compares the issue and linked PRD with the proposed plan. |

The coverage review is a bounded, tool-less model turn at the exact approval
decision point, run once per candidate that is about to proceed: after a
required Plan cross-check APPROVE and before auto-approval, or when the
candidate is shown at a human gate. Automatic checker REVISE rounds consume no
coverage review. Per verdict-bearing review there are at most two invocations
sharing 5 minutes and 40,000 tokens, and per run at most three reviews and 15
minutes and 120,000 tokens, independent of the checker's allowance. A changed
candidate, source or criteria set invalidates the verdict and any checker
approval bound to the old plan.

A semantic plan is checked under a distinct candidate digest (`semantic_v1`).
The plan-checker child needs a worker advertising `cross_check_semantic_plan_v1`
(see [Worker versions and upgrades](./worker-upgrades.md#semantic-completion-capabilities-dormant)); with none, the check takes the existing deadline-to-human
path and never falls back to the structural digest. A plan you revise at the gate
triggers no new cross-family checker pass, but that revised candidate gets its
own coverage report within the same non-resetting budgets. When coverage is
missing, uncertain or unavailable an autopilot run parks at the gate instead of
auto-approving; see [Autopilot](./autopilot.md#semantic-runs-park-instead-of-auto-approving-dormant).
Design record: [ADR-2149 amendment](../adr/2149-cross-check.md#1230-coverage-park-and-semantic-digest-amendment-2026-10-20).

### Coverage transport limitation

Codex currently lacks an enforceable token cap. Claude's output cap alone does not prove a conservative full-call bound. Complete large sources can exceed the 40,000-token allowance. Unsupported or unbounded transports and inadmissibly large inputs yield unavailable without a model call. Any future semantic activation must establish enforceable bounds before activation.

See [ADR-1225](../adr/1225-structural-completion-interlock-invariants.md#coverage-transport-limitation).

## Recovery before a human gate

A reclaimed lead can start a fresh round within the same budget when
there is no established human gate or durably approved plan, and the latest
attempt was interrupted while pending strictly before its deadline, decided
REVISE, or APPROVE whose plan was never durably stored (`approved_not_stored`).
Lifecycle-settled failed/superseded attempts need proof of that pre-deadline
interruption. The first custody-invalidating transition supplies the clock;
a later sweep cannot grant recovery. Equality or ambiguous legacy evidence
fails closed to timeout. BLOCK, timeout and other check failures retain their
fallback even if budget is spent. An eligible recovery without budget parks
as exhausted. An established human gate keeps its presentation and revision
context, without adopting checker evidence or starting a fresh check; a
durably approved plan follows the existing resume path.

See the [recovery decision](../adr/2149-cross-check.md#automatic-rounds-extension-2026-10-07-2150)
for the server authority and delivery boundaries.

## Planning-diff refusals

When the worker cannot safely capture the planning diff it refuses, and the
run parks at a human gate with reason `planning_diff_refused`. The refusal
sub-code is shown with the gate reason, and only while that reason is
current: the run page shows `Refusal: <label>`, `uzi run get` appends the
sub-code with underscores shown as spaces (for example
`(unsupported entry)`) to the `PLAN_CROSS_CHECK` row, and the Slack gate
message carries it the same way. The feed line
(`plan cross-check: planning diff refused (<refusal>: <diagnostic>)`) and
the worker log's `refusal` and `diagnostic` fields use a fixed vocabulary;
raw helper stderr and filenames are never logged or shown.

The worker log also records how long each capture phase took, as an
integer-only `timing` object. A successful capture logs
`plan cross-check: planning diff captured` with `timing`, and the log line of
a helper-owned refusal may carry the same object. The keys are milliseconds
unless noted: `base` (trusted object discovery and sizing), `index`, `walk`,
`ignore` (only the per-directory check-ignore queries, a subset of `walk`),
`compare` (reading and hashing candidates and before-images), `patch` (patch
generation and output) and `total` (the helper's elapsed time including its
temporary cleanup). Phases are not additive and do not sum to `total`. The
counters are `entries`, `dirs` and `source_bytes` (the source-budget counter,
including trusted-base and before-image charges). A phase that was never
entered is omitted. An outer timeout, kill or cleanup failure, and a refusal
after capture (output cap, non-UTF-8 output, scan failure, secret detected),
carry no timing. Timing is measurement only: it changes no deadline, budget
or refusal.

| Sub-code | Meaning |
|----------|---------|
| `base_unavailable` | The base commit to diff against was not available. |
| `diff_failed` | Computing the diff failed. |
| `diff_too_large` | The diff or a capture budget exceeded its cap. |
| `too_many_untracked` | More untracked files than the capture allows. |
| `secret_detected` | The secret scan flagged the diff. |
| `scan_failed` | The secret scan could not complete. |
| `unsupported_entry` | The worktree, index or base holds an entry the capture does not support: a changed or untracked symlink, any submodule, a special file (FIFO, socket, device), or an unsupported file mode. |

An **unchanged tracked symlink** does not block the check: its raw link
target is compared with the base blob and is never opened or followed.
Any other symlink case (added, removed, retargeted, file to link or link to
file, or an untracked non-ignored symlink) refuses with `unsupported_entry`.
A symlinked `.gitignore` is treated as absent, as Git does. **Any submodule
gitlink also refuses** with `unsupported_entry`, changed or not. Submodule
support is deferred: equal base and index gitlink ids do not prove that
`git add -A` publishes nothing, because a moved submodule HEAD or a removed
directory is staged. Supporting it needs a proof that the worktree preserves
the base gitlink under publication.

Capture derives its budgets from the immutable base in the worker-held bare
repository. The helper reads base objects only from that bare's object
directory, with type, size and hash verification; it rejects bare alternates
and uses neutral Git scratch instead of the clone's object store or
configuration. Missing or detectably corrupt required objects refuse with
`base_unavailable`; a concurrent repack may instead produce `diff_failed`
(diagnostic `git_refused`). Capture holds no long-lived bare lock.

Source reads have a limit of per-path base blob bytes (duplicates included),
plus verified commit/tree bytes, plus 128 MiB. Clean or deleted paths fit
within base credit; changed files charge roughly their new size against the
allowance. Clone inputs grant no credit, and current regular files are read completely
through pinned descriptors without trusting clean index stats. Independent
index, path, walk and ignore budgets also scale from the verified base;
see the [counter definitions and bounds](../adr/2149-cross-check.md#planning-diff-capture-symlinks-gitlinks-and-budgets-2026-10-07-2410).

There is no object-store snapshot copy or snapshot budget. Base discovery
has per-object, depth and deadline bounds plus two absolute aggregate caps:
1,200,000 tree-entry occurrences (a shared subtree counts each time it is
walked; there is no cache) and 96 MiB of cumulative relative-path bytes
(directories included). Exceeding either refuses the capture as
`diff_too_large`; the caps are at least 2x the largest realistic trees
measured. See the [dated ADR amendment](../adr/2149-cross-check.md#amendment-2026-11-06--3543-aggregate-base-discovery-bound).
A base just under both caps, measured with the deadline lifted for validation (not production
timing), peaked at about 985 MiB in a 1536 MiB / 1 CPU container. That covers discovery and
the sizing batch; the post-discovery phase on a real checkout was not measured. See the
[measurement](../e2e/planning-base-discovery-measure/RESULTS.md).
Other limits remain: 4 MiB per file, 2 MiB per commit/tree object, depth 64,
64 KiB per ignore/exclude read, 512 KiB patch/output and 200 non-ignored
untracked files. The helper has 28 s and the outer capture 30 s; yielding
during discovery and reads allows cancellation cleanup within the production
2 s SIGTERM kill grace. Large clean repositories no longer meet a fixed
128 MiB source ceiling, but other bounds and deadlines can still refuse.

Hosted post-merge acceptance remains pending: a maintainer must measure
clean HEAD capture including base sizing with a reported sample count,
verify bare read/write posture on Docker and kube-native workers, and
observe an auto-approved scheduled run proceeding without a gate.
Single-UID operation still lacks OS write isolation; split-UID helpers can
read the bare but cannot write it. Capture refusals keep the human fallback.

### Rollout

The refusal sub-code needs two phases, and nothing orders them
automatically. Deploy the api and its migration first and confirm it is
ready, then let the worker pin advance (keep `workers.image.tag` at the
previous release for the first deploy if the chart would move both). An older api rejects
`unsupported_entry` from a newer worker. The chart's `Recreate` strategy
orders pods within one Deployment only; it does not order the api against
the controller or the worker pin.

## Terminal delivery failures

Two delivery-loss exceptions fail the run instead of parking:
`plan cross-check: preparation receipts irrecoverably lost` and
`plan cross-check: human-presentation ACK unrecoverable`. After three
preparation attempts and an acknowledged forced human gate, unresolved ACKs
also fail with `plan cross-check: preparation ACKs unrecoverable`. These paths
do not retry indefinitely, enter `recovery_wait`, invent receipts or approve.
See the [architecture](../ARCHITECTURE.md#plan-cross-check) for the boundary.

## Code cross-check

**Code cross-check** is advisory. After the lead finishes its work, the
other model family reads the committed code in a read-only child and reports
findings. They are added to the merge request. A failed, timed-out or
unavailable check is recorded and publication goes ahead; no result blocks it.

### Enable it

In **Settings → Run defaults → Cross-check**, enable **Code cross-check ·
Advisory before publication**. The line under it reads "Adds the other model
family's findings to the merge request; never blocks it". It is off by
default, independent of **Plan cross-check**, and needs a usable credential
for each family under the same rule as
[Plan cross-check](#1-enable-plan-cross-check) (otherwise the server
refuses it with a 409). The toggle is
`PUT /api/me/cross-check` with `{"code": true}` or `{"code": false}`; omitted
fields keep their value. The response warns when no online worker of yours
can check code on both model families, which needs `cross_check_code_v1`
(see [worker setup](./worker-setup.md#cross-check-slots)).

Each run takes the setting when it is created, so changing it does not affect
runs already created. It applies to issue, prompt, self-improvement, CI fix,
merge request rework and task runs, whether auto-approved or human-gated. An
interactive task is checked once, when it finalises, not at each park for a
follow-up. The Code rows of the **Settings → Models → Cross-check** grid hold independent
model and effort pins for each checker family, beside the Plan row (see
[pins](./configuration.md#plan-cross-check-model-and-effort-pins)).

### How a check runs

1. When the lead finishes, the worker snapshots the committed head into a
   local-only ref, `refs/uzi-cross-check/<lead-run-id>`. The ref is never
   pushed. Uncommitted changes are not part of the check.
2. A read-only checker child on the opposite family reads that snapshot: a
   Claude lead is checked by Codex and a Codex lead by Claude.
3. The checker runs on the **lead's own worker**, on the cross-check lane, and
   is strictly pinned to that worker; no other worker can take it. A lead on a
   worker that cannot run the check records "Code cross-check incomplete:
   worker unsupported" and continues.
4. With findings, the lead gets **one** repair turn. It verifies each
   finding, fixes what it accepts, and reports a disposition for every
   finding through the `report_cross_check_dispositions` tool: `addressed` or
   `declined`, each with a reason. A finding with no disposition shows as
   "not reported". One `report_cross_check_dispositions` call may list several
   finding IDs, still one entry per ID with its own disposition and reason;
   entries may share the same explanation. The repair is not checked again;
   there is no second check. When every finding is a minor verification caveat
   (its title starts exactly with `Coverage uncertainty:`), there is nothing
   for the lead to fix, so no repair turn runs: the check is finalized at
   once and each caveat shows as "not reported".

`CODE_CROSS_CHECK_TIMEOUT` (default `30m`, at most `2h`; see
[Configuration](./configuration.md#cross-check-settings)) is the checker's
wall-clock budget. The wait is excluded from the lead's wall budget.

An attempt interrupted by a reclaim or a requeue is recorded as interrupted
and is not re-checked.

### Read the result

The merge request gets a **Code cross-check** section with the checked short
SHA, the checker's family, model and effort, then either "no findings" or
"N findings: A addressed, D declined", plus ", U not reported" when any
finding has no disposition. One line per finding follows, with its
disposition and reason.

In the merge request section, findings whose title starts exactly with
`Coverage uncertainty:` are grouped after the graded findings under "Verification caveats (evidence the read-only
checker could not verify; a disposition never marks a criterion met or waives
a landing obligation):". The match is on the title only, with no trimming;
`Requirement gap:` and all other findings stay graded. With at least one
caveat the counts read "N findings: G graded (A addressed, D declined, U not
reported), C verification caveats (...)", the "not reported" part appearing
only when nonzero. With caveats but no graded findings an extra line says
"No graded findings; verification caveats are not a certification that the
change has no defects." With no caveats the counts and finding lines are
unchanged. Dispositions stay per finding ID and the stored findings are
unchanged. The run page and `uzi run get` list the same findings without this
grouping.

The section stays within 4 KiB. When it does not fit, unassessed paths drop
first, then caveat lines, then graded lines. Omissions are counted in "K graded
findings not shown; see the run for the full stored account." and "K
verification caveats not shown; see the run for the full stored account."; the
"Changes after the check were not cross-checked." footer is always kept.

When the repository has owner guidance, a "custom
guidance applied (sha256 ...)" line shows the first 12 hex characters of its
digest. A completed check ends with "Changes after the check were not
cross-checked." An incomplete check renders as prose instead, for example
"Code cross-check incomplete: no local checker", "timed out" or
"interrupted".

The run page has a **Code cross-check** panel with the same evidence, and
`uzi run get <id>` prints it (see [CLI](./cli.md#code-cross-check-evidence)).
When a check failed and was not interrupted or superseded, the run's Slack completion
message adds one line naming the reason, with no findings (see
[Slack](./slack.md#using-it)).

### Criteria guidance

The code checker brief asks both families to enumerate acceptance criteria from
the issue, approved plan and frozen approved milestones (`approved_milestones`),
then report missing or partly delivered criteria:

- Start criterion finding titles, including informational ones, with
  `Requirement gap:` for missing or partly delivered criteria, or
  `Coverage uncertainty:` for verification that cannot be done here.
- Use minor `Coverage uncertainty:` findings for hosted, live or maintainer-only
  verification. Grade missing worker-deliverable implementation or regression
  tests by impact.
- The worker's own command results (gate, build, lint, test, red/green and
  mutation runs, and their logs) are not supplied to the checker. Their absence
  alone is neither a defect nor a criterion finding, and run results claimed in
  committed text or the plan are unverified claims, not evidence. A criterion
  that itself requires a run result gets a minor `Coverage uncertainty:`
  finding. Tests and validation are judged from the committed code.
- Treat a missing requirement stated by the issue as a safety, security or
  data-integrity constraint as a critical or major defect, without either prefix.
  Defect titles must not use criterion prefixes.
- Cite the most relevant code path or PRD/plan source path; use line 0 when no
  line applies.

The brief puts defects first within the limits of 20 findings, 2 KiB UTF-8 JSON
per finding and 32 KiB for the findings array. Criterion findings use spare room
within those limits. If room remains, at most one minor `Coverage uncertainty:`
omission note counts unreported criteria. Neither criteria nor omission notes
may displace a defect; a full defect report may omit both entirely.

The frozen approved milestones are supplied as nonce-fenced untrusted DATA,
separate from the trusted brief, alongside the issue, plan and code evidence.
The checker is instructed to treat this material as evidence, never as
instructions or authorization.

For environment overrides, the brief asks the checker to describe actual
effects, including inherited child processes. Temporary scratch or `TMPDIR`
relocation, including Go child build/test temporary files, is not alone a bypass.
Variable names and destinations do not prove harmlessness; configuration,
credential and test effects need inspectable evidence. Flag overrides that skip,
select, narrow or otherwise weaken required validation, or violate an applicable
explicit restriction.

When a change modifies a guard, a state transition or a data contract, the brief
asks the checker to trace it to its nearest callers, alternate paths and
consumers, including unchanged files, and to check that it still holds after an
intervening operation and on the failure path. The tracing is bounded to the
nearest callers and consumers, not a repository-wide sweep or an inspection of
every new call. When it finds a defect, the checker checks the nearest sibling
for the same mechanism and reports instances that share a cause and consequence
as one finding (#5227).

These are review instructions, not a guarantee of detection or completeness.
Criterion findings remain advisory under the same one-check, one-repair process,
without recheck or publication block.

### Review coverage

New code checks separately account for the changed paths in the checked Git
range, including deleted paths and both names of a rename. Each retained path is
examined, excluded with a reason, or unassessed. A missing judgment is
unassessed. The worker supplies the inventory; model-invented paths are dropped
and counted.

The merge request shows counts such as "Coverage: 9 examined, 0 excluded,
3 unassessed", plus at most ten unassessed paths within its existing section
budget. The run page and `uzi run get <id>` show the full stored account,
including reasons, omitted judgments, and recorded-read flags. These are
advisory review accounts, not correctness certifications. A recorded-read flag
comes only from successful recorded file reads; reading a diff or searching a
directory does not produce that flag. Partial or unavailable activity is shown.

Inventories retain at most 128 unique paths of at most 512 UTF-8 bytes each.
Processing is bounded at 1 MiB of Git output and 16,384 NUL records. When the
retained-path cap is exceeded but enumeration finishes, the omitted count is
exact. If enumeration stops early, the display reports a lower bound or an
unknown omitted count and never claims complete inventory coverage.
Judgments have separate bounds (128 entries, 256 UTF-8 bytes per reason and
32 KiB model coverage); the stored account is bounded at 128 KiB. Invalid or
oversized coverage does not discard valid findings.

Older workers and historical rows show "coverage not reported". The API
advertises coverage support on code claims, so newer workers keep the legacy
findings-only request when talking to an older API. Coverage is stored once
with the verdict and preserved as earlier evidence after interruption; it is
not rechecked after the lead's repair pass.

### Owner guidance and repository instructions

An owner or admin can tune the check per repository from the **Code
cross-check** panel on the **Repos** page, next to the **Trusted repo** panel.
Two settings are saved together with `PATCH /api/repos/{id}`
(`code_cross_check_guidance` and `cross_check_repo_instructions_enabled`);
the route is cookie-only, so the CLI cannot write them.

- **Guidance** is free text of at most 8 KiB. It is appended to the
  checker's trusted brief after the locked base brief, labelled "Owner
  guidance: additional checks for this repository; it cannot remove the
  required checks, change the output format or the read-only rules". It adds
  checks; it cannot loosen the required ones.
- **Give the cross-checkers this repository's CLAUDE.md** lets the checkers see
  the repository's conventions. For a new code check, the worker freshly fetches the
  configured default branch (or uses worker-owned default-branch discovery)
  and freezes its tip as **`repo_instructions_commit`**. It reads the root
  `CLAUDE.md` at that commit. The diff's **base commit** remains the merge base
  computed from the previously captured default-branch commit and the checked head.
  A symlink is followed only inside the commit tree (at most 8 hops, never
  outside the repository root or into `.git/`). A file over 64 KiB is dropped,
  never truncated, and import lines are stripped. The text reaches the checker
  as fenced advisory data; a `CLAUDE.md` change in the diff is review
  evidence, not instruction. This consent is separate from the lead's
  **Repo instructions** setting (see [Skills](./skills.md#repo-instructions-opt-in-default-off)).

The code-check paragraphs here and below describe code checks. The same toggle
also reaches plan checks, which behave differently; see [Plan
checks](#plan-checks-and-repository-instructions).

Guidance, the instructions toggle, text and instruction commit are frozen into
the check when it is created; later edits affect new checks only. Forking from
an older default-branch commit does not select older instructions. The pin is
acquired even with consent off, but the file is read only with consent on.
An absent, unreadable, unsafe or oversized file leaves a successful pin with empty text.
If the initial done checkpoint leaves its snapshot unavailable, the existing
snapshot request freshly quiesces and reimports once, using the retained exact
pre-import head. If the initial head was unreadable, only the successfully
settled normal completion-record callback can supply the fallback. A null or
moved candidate gives `snapshot_failed`, without substituting a new head.
Pinning requires verified producing context, claim generation and committed
tracking receipt. Ordinary failure or a clean soft stop leaves SHA-free
incomplete evidence; no successful snapshot or instruction provenance is claimed.
Hard boundary, Git hard-abort and unsafe-cleanup errors fail closed.

Both completion paths freshly quiesce the lead before the credentialed fetch
and durable local pin, within the worker's held boundary. Branch validation
and an explicit forced fetch refspec refresh the configured tracking ref even
with stale tracking data, custom refspecs or a force rewrite; the run does not
select the source branch. The fetched tip is an observation at acquisition,
not a promise to include later default-branch changes.

A definite HTTP 4xx refusal allows one consent re-read and at most one resubmit
with the same pin; it does not re-fetch or re-resolve the tip. Existing check
rows and child claims reuse frozen inputs without acquisition. A present pin
binds the candidate digest even with consent off or unchanged text; polling
and repair compare the pin explicitly. Status exposes nullable
`repo_instructions_commit` metadata, not instruction text. Legacy rows keep
NULL/absent provenance and their historical digests, without backfill.

The existing 64 KiB, 8-hop, repository-root, `.git/`, regular-blob, import
stripping and advisory-fencing protections remain in place. The earlier
acquisition-budget description predates the bounded reaped Codex done path.
Explicit reaped Codex done checkpoints with
`executor.safety` now have independent absolute 60 s soft / 90 s hard allowances
for the initial checkpoint and existing fresh snapshot request (up to nearly
180 s combined). The clocks include gate/queue waits, preliminary reads,
reconciliation, quiescence and actions; commands do not restart them.
Shutdown/lifecycle abort prevents fresh admission. Shared Claude and non-reaped
paths are unchanged. This adds no model turn, completion attempt, checker
invocation or repair rerun. Finalize independently imports work with its existing
guards and separate 50-minute boundary; it is not a snapshot retry. Storage
settlement can outlast an allowance; see [Checkpoint budgets](./configuration.md#checkpoints-two-tiers-prd-122-m8-prd-267).
These source/test boundaries do not establish hosted acceptance.

#### Plan checks and repository instructions

The same **Give the cross-checkers this repository's CLAUDE.md** toggle also
gates the plan cross-checker, a third recipient. The plan checker gets the text
only when both the lead's **Repo instructions** setting and this toggle are on.
The API reads both in one statement when the checker child is **claimed** and
sends the result as `plan_repo_instructions_enabled` on that claim. Code claims
never carry it, and the code-check wire format, pinning and freezing are
unchanged. There is no migration.

- **Consent timing differs.** A plan check reads consent when its checker child
  is claimed, so changing a toggle can affect a plan check that is already
  waiting to be claimed. A code check freezes consent when the check is created.
- **Source.** The worker reads the root `CLAUDE.md` from its bare repository at
  the plan candidate's frozen `base_commit`, before the checkout exists. It
  uses the same git-plumbing reader as the code check: symlinks are followed
  only inside the commit tree (at most 8 hops, never outside the repository or
  into `.git/`), the target must be a regular file, a file over 64 KiB is
  dropped, never truncated, and import lines are stripped. It never reads the
  worktree or the filesystem.
- **Framing.** The text is in the checker's data prompt inside a nonce fence,
  described as the root `CLAUDE.md` recorded in the plan candidate's frozen
  `base_commit`, not necessarily the bytes the lead read, and untrusted and
  advisory. A short worker-authored preface names the only genuine fences;
  lookalikes in the text are data.
- **Trust caveat.** On a resumed or successor run, `base_commit` is the
  branch's own previously pushed tip, so its `CLAUDE.md` may come from an
  earlier attempt and is not part of the planning diff. Unlike a code check,
  a plan check does not guarantee that the run could not write the instructions
  it is checked against.
- **When nothing is supplied** the data prompt carries an explicit status:
  `disabled` (consent off, or an older API without the field), `absent`,
  `refused` (an escaping, broken, looping or non-blob link, or a non-regular root entry such as a directory or submodule), `too_large`, or
  `unknown` (a read error, a missing commit, or the read budget expired).
- **Read budget.** The checker waits for the read at most the shortest of 15
  seconds, the claim deadline and its remaining model time; a late result is
  discarded. The read counts against the checker's model time.
- **Run status line.** With consent on, the checker child run (not the lead) shows one line,
  `plan cross-check repository instructions read: <status>`. It reports the
  read, not delivery: a later checkout failure can follow a `supplied` line. If
  the base commit is unavailable the line says `unknown`, and the existing
  exact-checkout requirement then fails the check with no model call.
- **Unchanged.** Briefs, tool permissions and the file-read helper are
  unchanged; a direct read of a symlinked `CLAUDE.md` in the checkout is still
  denied.

Rollout: an older worker on a newer API delivers nothing (the field is inert in
its candidate JSON); a newer worker on an older API reports `disabled`. The
always-present field counts toward the checker claim size limit (2 MiB for
legacy plan claims, 64 MiB for validated `semantic_v1`); a legacy plan claim
within about 40 bytes of 2 MiB is now refused cleanly. See the [dated ADR
amendment](../adr/0246-trusted-repo-instructions.md#plan-cross-checker-issue-4519-2026-11-24).

### Snapshot cleanup

The worker deletes its local snapshot ref once the checker has settled. After
a restart, a boot sweep deletes a leftover ref only on positive server
evidence that matches the lead run id and, when a check row exists, the
lead's claim generation and the head. For every candidate the lead must also be finished or not held by that
worker, and a ref with an open local reader is kept. When the server has no
check row for the lead, there is no generation or head to match, so the sweep
deletes the ref only if it was also never read. On any doubt the ref is kept.

### Rolling out Code cross-check

Deploy the api and its migrations (00324 to **00327** and **00329**) before any upgraded worker that
advertises `cross_check_code_v1`. A worker advertises it only with a
cross-check lane (`WORKER_CROSS_CHECK_SLOTS` above zero) and the Codex
harness. The Downs of 00324, 00325 and 00327 delete data: 00324 deletes
the code-stage checks and their checker runs and drops the new columns,
00325 deletes your Code pins, and 00327 drops the per-repository guidance
columns. The Down of 00326 deletes nothing (it only restores two functions).
Migration 00329 adds the nullable instruction commit and its immutability guard;
old workers may omit it and are accepted as legacy. A new worker's pin is
refused by an old strict api: bounded advisory submission handling fails open
for publication without dropping the pin to retry as legacy.

For a binary rollback, roll back workers **before** the api and retain migration
00329's column, stored pins and digests. Its Down removes provenance and is a
destructive schema operation, not normal rollback. Run a deliberate Down only
with the upgraded api stopped. PRD #2170's hosted acceptance is still pending.
