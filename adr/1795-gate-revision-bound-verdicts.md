# ADR-1795: A plan-gate verdict binds to the server-allocated revision it was sent against, not the worker's per-claim epoch

**Status**: Accepted
**Date**: 2026-09-27
**Deciders**: architect (design), team lead. Reviewed with the Codex peer (3 rounds).
**Issue**: GitHub issue [vtmocanu/uzi#1795](https://github.com/vtmocanu/uzi/issues/1795).
PRD: `prds/done/1795-gate-revision-bound-verdicts.md` (Decision Log carries the amendments cited
below).
**Related**: builds on the plan-revision loop and gate epochs of PRD #41
(`prds/done/41-plan-revision-gate.md`), the replayable verdict receipts and
`resume_plan_at`/`resume_plan_seq` replay cutoff of
[ADR-1604](1604-plan-gate-verdict-durability.md), the resumed-gate epoch bump for
executors without `resumesAtGate` from issue #1772, and PRD #37 (agent selection on
approve) and PRD #1247 M5 (`resume_plan_seq`).

## Amendment — 2026-10-15 (#3001, source-gate writes)

Incoming `gate_revision_v1` verdict binding does not fence a later recovered
presentation or terminal rejection against a gate change within the same claim
generation. A successful ownership read is only a snapshot; the source gate can
change before the write.

The negotiated `plan_revision_retry_v1` contract compares
`expected_gate_revision`, claim generation and unreleased ownership under the
same run-row lock as recovered publication, predecessor supersession or terminal
rejection. A stale source cannot mutate a newer plan, settle its inputs or grant
approval. Cancellation retains its epoch-exempt owner-stop behavior and
claim-generation/release fences.

Presentation refusals carrying `expected_gate_revision` count once per claim
generation toward the presentation refusal budget, even when that revision is
stale (#3081). Accounting commits before returning `ErrStaleRevisionSource`.
Source mismatches without a presentation refusal remain uncharged; ownership,
generation and released-claim fences remain authoritative.

Recognize an identical current presentation and payload with the same committed
receipt set after validating ownership and claim authority: its first accepted
publication may already have advanced the revision. Return that result without
publishing or adding pending settlement targets.
New presentations must match their source gate; historical identities and
changed payloads remain refused.

## Context

A plan-gate verdict (`approve_plan`, `reject_plan`, `revise_plan`) was matched to a gate by
the worker's **per-claim gate epoch**, taken when the verdict was routed, not by the plan the
human actually saw on screen. That produced two concrete faults.

1. **Report-response race.** The worker sends the `awaiting_approval` report and bumps its
   epoch only after that report resolves. The server makes the new gate visible the moment it
   persists the report — before its response reaches the worker — while the worker's steering
   poll loop runs independently. An approve created in that window routed at the OLD epoch,
   then got discarded as epoch-stale once the bump ran, and was settled `superseded` through
   the discard lane. The human had approved the plan on screen and got a stale-approve notice
   instead.
2. **No client-side anchor.** Nothing told the server which plan a web tab, CLI invocation or
   Slack card displayed. A human approving from a tab still showing plan N, while the run had
   already gated plan N+1, could approve an unseen plan whenever the verdict happened to route
   at the new epoch. Slack alone guarded against this, with its own `gate_ts` anchor check.

The epoch is per-claim and restarts at 0 on every new claim, so it cannot serve as the
judge: a verdict routed on a fresh claim always looks current against that claim's own epoch,
regardless of which plan it was written against. Only a fact that outlives the claim — a
revision the server allocates and stamps atomically with publication — can do that job.

## Decision

Bind every plan-gate verdict to a server-allocated **gate revision**, keyed by a
worker-minted **presentation id**, rather than fixing the report-response race by moving the
epoch bump earlier (rejected: still admits an old-plan approve during the report window, and
`bumpEpoch()` also opens the fail-closed replay window, so moving it can end that protection
early with no way to roll back concurrent routing or discards already in flight).

**D1. Gate presentation identity.** The worker mints a presentation id for each gate it
shows. A retry of the same report (lost response), or an SDK or Codex resume re-presenting
its persisted unapproved plan at the gate, reuses that id; every other gate (fresh plan,
revision, a stub resumed gate or a Codex re-plan) mints a new one, even when the plan text is identical —
text or status equality cannot tell these cases apart. The server maps a presentation id to a
monotonically increasing per-run gate revision: a new id allocates `revision + 1` atomically
with persisting the report; a retry or re-presentation succeeds only for the run's current
presentation and only with an unchanged approval-relevant payload (`plan_md`, milestones,
required capabilities, required tools, size class — **not** `plan_changed_files`, which is
advisory worktree evidence recomputed each round and excluded from identity, amendment A1,
2026-09-27). A historical id (any presentation older than current) is refused, so a replayed
old presentation can never overwrite a newer gate.

A refused report — a historical id, a changed-payload conflict on the current id, or a stale
adoption (D4 below) — is a **failed gate report** (amendment A3, 2026-09-27): it never
publishes the refused payload as a new gate, and is never retried under a fresh id. The
worker confirms no revision and takes no verdict; it parks through the existing
transient-recovery path (`recovery_wait`), and the next claim re-presents. Repeated refusals
are bounded: the server counts a refusal once per claim generation, under the same run-row
lock and claim fencing as the report, and the refusal that would push the count past
`RUN_GATE_REFUSAL_MAX` (default 3, `0` = unlimited) fails the run with fail origin
`gate_presentation_refused`. A successful publication resets the count. This applies only to
plan-gated run paths (issue runs and any other kind reaching `awaiting_approval` through the
human gate); chat, judge and autopilot never allocate a gate revision.

**D2. Stamping under the run-row lock.** Every insert of a gate verdict takes the same
run-row lock as gate publication and binds the input to the run's current gate revision
inside that statement — an UPDATE-backed insert obtains it through `RETURNING`, never a
sibling snapshot read — so an insert cannot bind to a stale revision across a concurrent
publication. The `expected_gate_revision` check (D5) runs under the same lock, before any
side effect: a mismatch inserts nothing and changes nothing (no agent selection, milestone
freeze, `revise_count` increment, `stop_kind` stamp, or capability clear).

**D3. Three input bindings, persisted.** A verdict row carries one of:
- **bound(N)**: stamped with revision N; the worker takes it only at the gate whose revision
  is N (exact match), bypassing the epoch and replay-cutoff checks for it (otherwise a
  matching input could be discarded before revision matching even runs);
- **unbound**: created while no gate was visible. An unbound **approve** can never act on a
  later gate — it is disposed of as stale with a feed notice, through the existing discard
  lane. An unbound **reject** or **revise** keeps today's legacy handling, which is
  fail-closed on its own terms (a reject only stops the run, a revise only re-plans and
  re-gates), so a reject sent during initial planning still stops the run at its first gate,
  and pre-gate revise feedback is taken at the first gate (amendment A2, 2026-09-27 — narrowed
  from an earlier draft that would have disposed of every unbound verdict);
- **legacy**: no binding recorded (rows from before the migration, or an api without this
  feature); today's epoch and replay-cutoff behaviour, unchanged.

Absence of the field is legacy; an explicit unbound value is never treated as legacy.

**D4. Worker protocol and compatibility.** A new capability (`gate_revision_v1`) gates the
wire fields; the report ACK carries the allocated revision, and the claim carries the
persisted presentation id and revision for a gate resume. An old worker against a new api:
the api still stamps, the worker ignores the fields, behaviour is today's (epoch matching). A
new worker against an old api: no fields arrive, every input is legacy. A new api receiving
an old worker's report (no presentation id) allocates a new revision unconditionally; the
persisted gate then has a revision but no presentation id. A new worker resuming such a gate
sends an explicit `adopt_gate_revision: N`, never inferred from an unchanged payload (an
identical-text stub gate or Codex re-plan would look the same); the server accepts the adoption only
under the run-row lock when the current revision is N, its id is null, the payload matches,
and claim fencing passes — then binds the id to N so a pending bound approve still counts.
Any other state is a stale-adoption refusal, itself a failed gate report under D1's refusal
accounting. The api advertises support for the new report fields in the worker register
response, so an older api's strict request decoding never sees an unknown field from a newer
worker.

**D5. Client-supplied expected revision.** The run DTO exposes `gate_revision`.
`POST /api/runs/{id}/inputs` gains an optional `expected_gate_revision` for the three gate
verdict kinds; present and different from the run's current revision (or the run not at the
gate at all) answers 409 `gate_revision_mismatch` naming `current_gate_revision`. Omitting it
keeps today's behaviour for older clients and scripts. Each consumer binds to the revision it
**displayed**, captured when the human starts the action and retained through any
confirmation, never refetched at submission: the web gate UI and its reject/revise/
capability-override dialogs; the TUI's confirmation capture; the CLI's
`--expected-gate-revision`, defaulting (only while the run is `awaiting_approval`) to the
revision read at invocation, which proves the verdict targets the gate current at that
moment, not a plan read earlier — a mismatch exits 5; Slack's gate cards and text-reply flows,
which persist the originating card's revision alongside the existing `gate_ts` anchor.

## Consequences

- **The report-response race (fault 1) closes.** An approve routed in the gap between report
  persistence and ACK now binds to the revision the persisted report allocated, not to a
  per-claim epoch that has not bumped yet, so it is taken rather than discarded.
- **A stale client surface (fault 2) is refused, not silently misapplied.** Any client naming
  the revision it displayed gets a typed 409 instead of an approval landing on a plan it never
  showed.
- **Rolling upgrade is bounded but safe.** A bound row replayed to an old worker is matched by
  epoch (today's behaviour), so the fix is only as wide as the new-worker fleet; the
  capability makes that state observable rather than silent.
- **A dead-forge-style lifetime cap for refusals**, mirroring `RUN_FORGE_UNREACHABLE_MAX_PARKS`
  and `RUN_LIMIT_MAX_WAITS`: a run stuck re-presenting a gate it cannot durably publish does
  not park forever.
- **The epoch and #1604's replay-cutoff machinery are not removed.** They remain the legacy
  path for rows and peers that predate this capability (D3); a later cleanup can retire them
  once every supported worker advertises `gate_revision_v1`.
- **Lock contention** from run-row locking at both publication and every verdict insert is
  bounded to one run; there is no cross-run lock.

## The seam every future verdict path and gate path must respect

1. **A gate revision only advances on an accepted publication.** Never allocate one for a
   refused report (historical id, payload conflict, stale adoption) — a new verdict path that
   allocates on a refusal reopens B3-style double-allocation risk.
2. **A verdict insert must stamp its binding from the SAME locked read that decides the
   run's current gate state**, never from a sibling snapshot taken before or after the lock. A
   new insertion seam that reads the revision outside the lock (or after releasing it) can bind
   to a revision a concurrent publication has already superseded.
3. **`expected_gate_revision` (or any future client-anchor field) is checked before any side
   effect of the verdict**, under the same lock as the stamp. A future field that authorizes an
   agent-selection write, a milestone freeze, or a capability clear before this check runs
   reopens the exact race this ADR closes.
4. **`plan_changed_files` (and any future purely-advisory, recomputed-per-round field) never
   joins approval-relevant payload identity.** Adding it back would make a same-gate reclaim
   whose tree listing merely changed look like a new presentation (A1).
5. **An unbound approve is always disposed of; an unbound reject or revise always follows the
   pre-existing legacy path for that kind.** A future gate path (a new run kind, a new
   verdict type) that skips this distinction must justify it explicitly — treating every
   unbound verdict uniformly was tried and rejected (A2) because it broke the
   already-fail-closed handling reject/revise had before this feature existed.
6. **A client that displays a plan revision must retain it through confirmation, not refetch
   at submit time.** Refetching defeats the entire client-anchor guarantee of D5: a refetched
   revision always matches whatever is current, which is exactly the unguarded behaviour this
   ADR replaces.
7. **The refusal cap counts once per claim generation, fenced the same way the report itself
   is fenced** (ownership, claim generation, unreleased claim, non-terminal status). A report
   from a claim that fencing has already superseded neither counts toward the cap nor can push
   the run to `gate_presentation_refused`; only a refusal from the run's still-current claim
   counts.

## Amendment 2026-11-22: Codex gate re-presentation (#3253 / PR #4599)

The owner confirmed Codex resume-at-gate replay; see
[ADR-1604](1604-plan-gate-verdict-durability.md). D1's existing re-presentation
rules now apply to Codex as well as the SDK. The original stub/Codex examples
have been qualified above: a genuine Codex re-presentation may retain/adopt its
persisted identity; a fresh Codex re-plan still mints a new presentation, even
when its text is identical. Payload equality alone remains insufficient, and
all explicit adoption, binding and claim fences are unchanged.

## Amendment 2026-12-01: retained same-gate handoff (#4158, partial)

Status: **partial**. This amendment covers the shapes listed under "Built" only; #4158 stays
open for the items under "Not built". Related: [ADR-1604](1604-plan-gate-verdict-durability.md)
(its amendment of the same date states the durable-approval boundary),
[ADR-4201](4201-in-place-credential-switch.md) and [ADR-4365](4365-retained-source-end-hold.md).

**Problem.** A run held at an unapproved cross-check human gate (a gated check, or a required
check forced to a human gate) that is reclaimed on the legacy retained route reached the
claimed row with a gate it could not re-present: the api refuses `running` without an applied
approval bound to the gate's current revision, so the run looped at `claimed`.

**Ordering (the contract).** A claim for a retainable gate is handed the gate back without
provider work, in this order: (1) the api proves the gate retainable and tells a capable
worker (S1); (2) the worker re-presents the *same* gate at the *same* revision N while the
source row is still `claimed` (S3); (3) it waits for a bound approve; (4) only after that
approve is durably applied and active does it send `running` with the switch fence (S2); (5)
the unchanged retained recovery then runs. Nothing before the applied `running` ACK starts an
implementation turn, a recovery attempt or a provider call.

### Built

- **Capability and S1, `resume_gate_retainable`.** The capability is `retained_gate_handoff_v1`;
  the claim field is sent only to a worker that advertises it, and an absent field means the
  worker does not admit. The api computes it in the claim transaction under a savepoint (any
  error yields `false`, never a failed claim), the run row is read locked; the other reads are plain SELECTs inside the rolled-back savepoint. It is true only for a
  Claude run on the gated or required lane, status `claimed`, not approved, with the exact
  session, revision, presentation, snapshot digest and plan/milestone content the persisted gate
  carries, and with no semantic-planning, checkpoint-witness or revise shape. The check builds
  the very report body the worker will send (`handoffWireReport`) and runs it through the live
  classifier, which must answer retain with no refusal. The worker's TypeScript builder is pinned
  to the same body by `fixtures/retained-gate-handoff/wire-report.json`.
- **S3, `require_claimed_source` on the re-presentation.** Admitted only when the source row is
  `claimed` at the claim's generation, unreleased, held by this worker, with the reported session
  equal to the locked row's session (the gate digest excludes the session), and the classifier
  says retain with no refusal; or when it is the exact lost-ACK retry at `awaiting_approval` for
  the same generation, presentation and session (the retry re-runs the awaiting_approval
  transition: the gate and revision are unchanged and the refusal-count reset is re-applied, but
  `status_since`, `updated_at` and health are rewritten, so the approval-idle timing restarts).
  Anything else is 409 `retained_handoff_refused` with no write and no refusal count. This is what stops a row
  that heartbeat readoption already moved to `running` from being re-presented.
- **S2, `require_no_switch_pending` on `running`.** Inside the existing locked fence, a flagged
  report is refused with 409 `switch_pending` (no write) while a credential-switch signal is
  pending. Unflagged callers are unchanged.
- **Shape.** Both flags demand the exact key set (S3: the handoff body's field set; S2: status,
  positive generation, the flag, optional session); anything else, and any flagged eval-trial
  report, is 400 `retained_handoff_shape`. The checks run at the decoder and again on the structs.
  No migration, no new status, no change to the shared SetRunRunning or SetRunAwaitingApproval
  SQL.
- **Worker handoff.** On a legacy retained reclaim of an unapproved cross-checked human gate,
  with the server proof, the in-place switch hold open and the exact-hold bootstrap below
  satisfied, the Claude worker runs the ordering above. Admission requires the first `running`
  ACK to have been `claimed` and unapplied, so a row already readopted to `running` stays on
  today's route (next paragraph). The report is one logical send, by a dedicated single-send client
  branch with no field-stripping or degraded resend (the client may re-POST the identical bytes on a transient transport error): no registration evidence, no checkpoint publication, no stripping resend, and the body
  must survive redaction unchanged; a 400, 409, strict-decode error or unknown ACK is a custody
  stop. The registry phases advance only on applied ACKs.
- **Identity re-check.** Before each effect (S3, approve take and commit, S2) and after each await,
  the worker re-checks the claim generation, its current registry token, the register nonce and
  that its custody entry is still installed. A buffered reject before presentation requires a
  fresh read of the claimed source. An approve, reject or deadline after presentation requires a
  fresh read of the awaiting_approval source. Both reads require G, an unreleased claim and
  revision N. An unreadable or divergent source stops with custody kept. The reject read cannot
  fence a same-generation phase change that lands before the later terminal write. The applied S2
  ACK must lift the handoff's exact custody entry before recovery. A terminal sweep or a
  replacement in the ACK window stops the flight.
  The single send accepts only an ACK naming the exact run and refuses a 200 body saying
  `applied:false`.
- **Custody stop.** A revise observed before approval receipt dispatch, a credential switch that interrupts handoff before the applied S2 ACK,
  an uncertain receipt, a legacy reply without receipts, an ownership change, pause, disk, wall
  or shutdown before recovery, the approval deadline, and any refusal or unknown answer to a flagged
  report end the flight with the clone, journal, guarded inventory and recovery hold kept, and no
  failed report (the api admits a failed report carrying `expected_gate_revision` only under a
  stamped `plan_rejected` stop, which a deadline never has). A reject, a definitive refusal of the
  approval and a trusted-execution refusal fail the run visibly, custody kept. A queued revise is not applied: the api still marks
  the gate retainable, so each reclaim stops again until the requeue cap (not proven by a test).
  A same-revision revise can still commit after the worker's precheck and before the server applies
  the approval receipt. The generic APPLIED transaction does not order those two verdicts.
- **Custody authority (worker side).** While the handoff is unrecovered, a worker-side authority
  refuses recovery-hold release, settle and FINAL for any generation below the protected
  generation G (omitted or unknown generations included) before any request: no POST, no
  attempt charge, the saved request kept. *Bootstrap:* a unique guarded hold at G from the
  recovery-hold listing plus the claim's repo id, then verified as the exact hold (open, this
  worker original and live, this run, current claim generation G, non-terminal run) and
  re-checked after every await. Zero or several guarded holds, a failed read, or a changed
  token/generation/nonce means no authority and no handoff. *Lifting:* only on an applied
  `running` ACK for the exact claim, an applied `running` ACK for a newer claim on this worker, or a
  verified terminal run (read from the exact hold; closed proof on a non-terminal run never
  lifts). *Boundaries:* it protects against this worker's own lower-generation legs; it does not
  survive a process restart (accepted, as bounded by #3859 and #3960), and a request already
  `sent` before admission may still commit, after which S3 refuses and the flight stops.

### Readoption residuals

Readoption (heartbeat: frozen readopt, fail and requeue of runs missing from the snapshot, one
transaction) interacts with the handoff as follows; the LiveDB cases a to d2 pin it.

- A heartbeat departure after the presentation is requeued and charged within budget; the G+1
  reclaim re-runs the handoff at the same revision N (case b). No LiveDB case pins a charged
  requeue before the presentation.
- At the requeue cap the recovery hold stays open and the run parks in `recovery_wait`; it is not
  failed `worker_lost`.
- A readoption to `running` after the claim makes S3 refuse the presentation and the flight stops
  with custody; after a durable presentation S2 is not reached without an applied approval.
- Over-budget wall readoption leaves the run at `awaiting_approval`, not parked: residual
  [#4891](https://github.com/vtmocanu/uzi/issues/4891), known and not fixed here.
- During a mixed-version roll, a legacy consume-on-read approve that arrives during the handoff
  wait causes a custody stop and the owner must approve again.
- Repeated custody stops are expected to be bounded by the requeue cap; no test proves that bound.

### The readopt-before-first-report route (C1) is existing behaviour

The current heartbeat readoption fence (#4961) leaves an unapproved human-gated cross-check
lead with a stored plan queued. A current bound approval for the presented payload permits
readoption to `running`, and that source stays ineligible for the handoff. The original C1
observation below concerns a legacy row already readopted to `running` without approval. The
first `running` report is refused (`applied` false, echoing `running`), yet the legacy runner
proceeds into retained recovery and re-presents the gate. The narrowed enforcement
statement: *no implementation turn before an exact bound approval is durably applied* rests on
`reportState`'s throws, namely `CredentialSwitchSignal`, a sticky `InputReceiptError` and
`StaleClaimError`, and not on a `running`-ACK check; publication is fenced separately. The loop-top
`reportIteration` ignores `ack.applied`, so (C1-b) if the api refuses `running` after a bound
approve was durably applied (for example because the stored plan no longer matches the presented
payload), an implementation turn still starts. `SetRunRunning` requires the stored plan to match the
presented payload as well as the applied bound receipt, so in that case the receipt does not prove
exact approval of the plan the worker implements. This is identical on the base and is not fixed
here; it is raised for owner review under the plan's C1 stop-and-escalate rule rather than folded
into this slice.

C1-b is closed for Claude-bound leads by the 2026-12-05 amendment below (#4939); Codex-bound leads
keep it (see that amendment's residuals). The text above is kept as history of the gap.

### Not built (why #4158 stays open)

- Revise preparation at the handoff: revise keeps precedence and ends in a custody stop.
- Credential-switch serving at the handoff: a switch is a custody stop.
- The fenced owner hold.
- The shapes that keep today's behaviour: semantic planning, no-session and checkpoint-witness
  gates.
- Restore-route claims, claims without the in-place switch hold, and claims against an api without
  `recovery_held_publication_v2`.
- The `PendingRecoveryCaptureError` site.
- Worker-memory receipt continuations, fresh resumes, eval trials, flights without an in-place
  credential route, and a reclaim on a different worker (no retained journal there) keep today's
  behaviour.

### Amendment 2026-12-05: confirmed running before implementing an approved gate (#4939)

After a human approve on a Claude cross-checked plan gate (`plan_cross_check_gated` or
`plan_cross_check_required`, not auto-approved, not Codex-bound), no implementation provider turn
starts until the worker holds a confirmed `running`. This covers the first-flight gate and the
legacy resumed-gate route, including the C1 readopted row, and closes C1-b above for Claude-bound
leads.

- **The proof.** The flagged S2 report (`require_no_switch_pending: true`, the #4158 fence) is
  refused 409 `switch_pending` under the run-row lock while a credential switch is pending at the
  generation. Its applied ACK carries the transaction-derived LeadReconciliation, which must match
  this gate's own applied `awaiting_approval` reconciliation: claim generation, presentation id, gate
  revision, payload digest, current plan sha256, and `plan_cross_check_settled` true. The worker
  compares against the server's presentation-time capture and does not hash the plan locally.
- **Where.** `gatePlan`'s settle is the shared boundary (precedent: the witness revise arm). An
  implementation-admission latch on the flight is deferred when a credential switch refused or
  interrupted the approve's APPLIED receipt, or was already delivered before the flagged report went
  out; it is then confirmed at the implement loop top in `reportIteration`. An iteration park while
  the latch is pending takes the retained stop below. A pre-launch guard `admitImplementationTurn` in the SDK executor's `driveTurn`
  (implement phase, after the tool refresh, nothing awaited before `startTurn`) serves a pending
  switch for this generation in place, or refuses while the latch is pending. Only flights whose
  latch was ever armed are affected.
- **Answer mapping.** Local cancel, claim fence, shutdown and pause/stale lifecycle aborts keep their
  arms. Refusal-ACK fields are read only when the ACK names this run with a readable status:
  stale claim raises `StaleClaimError` (wall: server wall park); cancelled takes the cancel arm;
  paused with `budget_exhausted` is a server wall park; paused with no hold reason is an owner
  pause; completed or failed takes the terminal-ACK stop. Everything else stops in retained recovery
  (`ApprovedRunningUnconfirmedStop`): `switch_pending`, an untyped 409, a 400 from an older API, 404,
  transport exhaustion, an unreadable ACK, a failed proof, and a credential switch stamped after the
  approve applied but not yet delivered when the flagged report is sent. That stop reports no failure, starts no provider turn, keeps the clone, session and hold,
  and installs no custody authority (unlike the #4158 handoff). A paused ACK with a non-budget hold reason is deliberately this retained
  stop. A non-switch receipt failure keeps the existing receipt arm (the run is reported failed), at
  settle and at the loop top alike; an uncertain receipt give-up therefore also ends failed here,
  unlike the #4158 handoff's custody stop.
- **First-flight behaviour change (maintainer decision 2026-12-02).** A refused `running` after an
  applied approve now stops the run with work kept instead of starting one implementation turn.
- **Switch boundary.** The guard covers every switch the worker has received before launch. A stamp
  committed after the confirmed `running` but not yet delivered at launch is an ordinary mid-turn
  switch served in place (ADR-4201); no worker-only check closes that race.
- **Crash model (process crash only; no storage or power-loss claim).** A crash before the approve's
  APPLIED commit: reclaim re-presents the gate. A crash after APPLIED and before S2 commits, or with
  S2 committed and its ACK lost: the next claim resumes approved and is gated only by its first
  `running` (residual).
- **Residuals.** Repeated stops are not proven bounded: the requeue bound is unproven (see
  "Readoption residuals"), and #4891 records an over-budget case that escapes charging. An API without the S2
  fence and reconciliation stops every approved cross-checked gate, so roll the API first. Codex-bound
  leads are unchanged. A `plan_approved === true` reclaim skips the gate. The semantic route is
  included and fails closed without proof.

## Alternatives considered

- **Bump the epoch earlier, before the report is sent.** Rejected: still admits an
  old-plan approve during the report window, and moving `bumpEpoch()` (which also gates the
  fail-closed replay window from ADR-1604) forward can end that protection early with no way
  to undo concurrent routing or discards already in flight.
- **Infer adoption of an id-less legacy gate from an unchanged payload.** Rejected: an
  identical-text stub resumed gate or Codex re-plan is indistinguishable from a genuine re-presentation
  by payload alone; adoption is an explicit `adopt_gate_revision` operation instead.
  Prevented a real ambiguity — a stub resumed gate or Codex re-plan can repeat the plan text
  verbatim without being the same presentation.
- **Treat every unbound verdict the same way (disposed of).** Rejected (A2): a reject or
  revise sent while no gate was visible already had fail-closed, useful legacy handling (stop
  the run; re-plan at the first gate); disposing of it as stale would regress behaviour users
  already depend on, for no safety gain — only an unbound approve can ever authorize an unseen
  plan.
- **Include `plan_changed_files` in approval-relevant payload identity.** Rejected (A1): it
  is advisory worktree evidence recomputed every round, not part of what the human is judging
  when they approve; including it would spuriously invalidate a same-gate reclaim whenever the
  worktree listing merely changed.
- **Retry a refused report under a fresh presentation id.** Rejected (A3): would let a
  historical-id or conflicting-payload report eventually publish anyway, defeating the refusal
  itself; a refused report is final for that presentation, and the worker must obtain a fresh
  claim.
